// Package desktop owns the MyGo window, not a separate gallery state machine.
package desktop

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/webview"
	"github.com/egoist/mygo"
)

// packaging/make-icons.py scales the same line drawing as the web favicon.
// AppIndicator needs a small square image, while compositors that read the
// window icon get the larger one.
//
//go:embed assets/touko-64.png
var trayIcon []byte

//go:embed assets/touko-256.png
var windowIcon []byte

// The tray and its menu must stay reachable for as long as the process runs:
// MyGo resolves a clicked item through weak references, so a collected menu
// would leave every tray entry visibly present and silently dead.
var (
	trayMu      sync.Mutex
	trayHandle  *mygo.Tray
	trayMenuRef *mygo.Menu
)

// session is the running app the tray menu acts on.
type session struct {
	window   *mygo.Window
	loopback string
	stateDir string
	output   io.Writer
	// quitting tells the close handler to let the window close: MyGo abandons
	// the whole quit when any window refuses, so hiding must stop once the user
	// has actually asked to leave.
	quitting  *atomic.Bool
	beginQuit func()
	ctx       context.Context
}

// Run must run on the main goroutine: MyGo drives the OS webview on that thread.
// It opens the same embedded UI and API as serve, keeping all Git and token IO
// in Go. Closing the window hides it into the tray while the loopback server
// keeps running; quitting — from the tray menu, the window manager, or a signal
// — cancels and joins requests before closing SQLite.
func Run(stateDir string, port int, output io.Writer) (err error) {
	mygo.App.SetName("TOUKO")
	if !mygo.App.RequestSingleInstanceLock() {
		return nil
	}
	applyProxy := startGitProxy()
	// MyGo owns OS signal handling and its native quit event loop.
	ctx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	// MyGo permits the runtime probe on any goroutine. Overlap library
	// loading with GTK startup, but never create a window before it finishes.
	available := make(chan bool, 1)
	go func() { available <- mygo.WebViewAvailable() }()
	dir, err := app.StateDir(stateDir)
	if err != nil {
		return err
	}
	service, err := app.Open(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, service.Close()) }()
	applyProxy()
	host, err := webview.Listen(ctx, service, os.Getenv("GITHUB_TOKEN"), port)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, host.Close()) }()
	host.SetFileOpener(openLocalPath)
	if _, err = fmt.Fprintf(output, "TOUKO MyGo: %s\nState: %s\n", host.URL, dir); err != nil {
		return err
	}

	// The capability protocol must exist before the window that fetches it.
	clipboard, err := newClipboardBridge(host.URL)
	if err != nil {
		return err
	}
	defer clipboard.close()
	watch, cancel := context.WithCancel(ctx)
	var quitting atomic.Bool
	var watcher sync.WaitGroup
	defer func() { cancel(); watcher.Wait() }()
	beginQuit := func() {
		quitting.Store(true)
		cancelRequests()
		cancel()
		host.BeginShutdown()
	}
	defer mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { beginQuit() })()
	defer mygo.App.OnQuitCanceled(func() { quitting.Store(false) })()

	// Both callbacks run on MyGo's main thread. An activation queued during
	// app.Open can be delivered before our WhenReady callback.
	var window *mygo.Window
	var pendingFocus bool
	defer mygo.App.OnSecondInstance(func(_ []string, _ string) {
		if window == nil {
			pendingFocus = true
			return
		}
		showWindow(window)
	})()
	var startErr error
	mygo.App.WhenReady(func() {
		if !<-available {
			startErr = errors.New("MyGo requires the system webview: GTK 4.14+ and WebKitGTK 6.0 on Linux, WebView2 on Windows, or WKWebView on macOS")
			mygo.App.Quit()
			return
		}
		window = openWindow(host.URL, func(rawURL string) bool {
			parsed, parseErr := url.Parse(rawURL)
			if parseErr != nil || !strings.HasSuffix(parsed.Path, "/image") {
				return false
			}
			targetPath := parsed.Path
			go func() {
				if openErr := host.OpenAssetByRequestPath(ctx, targetPath); openErr != nil {
					fmt.Fprintf(output, "Could not open image %s: %v\n", targetPath, openErr)
				}
			}()
			return true
		})
		if pendingFocus {
			showWindow(window)
		}
		if iconErr := window.SetIcon(windowIcon); iconErr != nil {
			fmt.Fprintf(output, "Window icon unavailable: %v\n", iconErr)
		}
		mygo.BindAs("DesktopClipboard", clipboard)
		mygo.BindAs("DesktopDialog", &dialogBridge{window: window, clipboard: clipboard})
		mygo.BindAs("DesktopShell", shellBridge{})
		if attachErr := clipboard.attach(window, window.Page()); attachErr != nil {
			fmt.Fprintf(output, "Clipboard paste unavailable: %v\n", attachErr)
		}
		ready := session{
			window: window, loopback: host.URL, stateDir: dir, output: output,
			quitting: &quitting, beginQuit: beginQuit, ctx: ctx,
		}
		// Hiding is only offered when the tray can bring the window back. Without
		// a tray host the window keeps ending the process, so the app can never
		// end up running with no way to reach it.
		if trayErr := ready.addTray(); trayErr != nil {
			fmt.Fprintf(output, "Tray icon unavailable (%v); closing the window stops TOUKO.\n", trayErr)
		} else {
			fmt.Fprintf(output, "Closing the window hides it; reopen or quit from the tray icon.\n")
			window.OnClose(ready.onClose)
		}
		watcher.Go(func() {
			if host.Wait(watch) != nil {
				mygo.App.Quit()
			}
		})
	})
	err = mygo.App.Run()
	if startErr != nil {
		return startErr
	}
	return err
}

// onClose turns a window close into a hide, unless the app is already leaving.
func (s session) onClose(event *mygo.CloseEvent) {
	if s.quitting.Load() {
		return
	}
	event.PreventDefault()
	s.window.Hide()
	fmt.Fprintf(s.output, "Window hidden; still serving %s.\n", s.loopback)
}

// addTray always offers a menu action for hosts that do not forward clicks.
func (s session) addTray() error {
	// Failures are reported on stdout: the window may be hidden when an item is
	// chosen, so a silent no-op would look like a broken menu.
	launch := func(what string, open func() error) func(*mygo.MenuItem, *mygo.Window) {
		return func(*mygo.MenuItem, *mygo.Window) {
			go func() {
				if err := open(); err != nil {
					fmt.Fprintf(s.output, "Could not open %s: %v\n", what, err)
				}
			}()
		}
	}
	menu := mygo.NewMenu([]*mygo.MenuItem{
		{ID: "show", Label: "显示主窗口", Click: func(*mygo.MenuItem, *mygo.Window) {
			showWindow(s.window)
		}},
		{ID: "open-browser", Label: "在浏览器中打开", Click: launch("the browser", func() error {
			return mygo.Shell.OpenExternal(s.loopback)
		})},
		{ID: "open-state", Label: "打开工作区目录", Click: launch("the workspace directory", func() error {
			return openLocalPath(s.ctx, s.stateDir)
		})},
		{Type: mygo.MenuItemSeparator},
		{ID: "quit", Label: "退出 TOUKO", Click: func(*mygo.MenuItem, *mygo.Window) {
			s.beginQuit()
			fmt.Fprintf(s.output, "Quitting from the tray icon.\n")
			mygo.App.Quit()
		}},
	})
	tray, err := mygo.NewTray(mygo.TrayOptions{Icon: trayIcon, ToolTip: "TOUKO 图片库", Menu: menu})
	if err != nil {
		return err
	}
	tray.OnClick(func() { showWindow(s.window) })
	trayMu.Lock()
	defer trayMu.Unlock()
	trayHandle, trayMenuRef = tray, menu
	return nil
}

func showWindow(window *mygo.Window) {
	window.Show()
	window.Focus()
}

func openWindow(origin string, onOpenSameOrigin func(string) bool) *mygo.Window {
	window := mygo.NewWindow(mygo.WindowOptions{
		Title: "TOUKO", URL: origin, Width: 1440, Height: 960, StateKey: "main",
		MinWidth: 390, MinHeight: 600, BackgroundColor: "#ffffff",
		// MyGo refuses Go method calls from an origin it does not trust, so the
		// clipboard bridge would silently never appear on the page.
		Page: mygo.PageOptions{DevTools: mygo.DevToolsDisabled, TrustedOrigins: []string{origin}},
	})
	page := window.Page()
	page.OnWillNavigate(func(event *mygo.NavigateEvent) {
		if webOrigin(event.URL) != origin {
			event.PreventDefault()
		}
	})
	page.SetWindowOpenHandler(windowOpenHandler(origin, onOpenSameOrigin))
	page.SetPermissionHandler(func(mygo.PermissionRequest) bool { return false })
	return window
}
