package desktop

import (
	"context"
	"errors"
	"log"
	"net/url"
	"strings"

	"github.com/egoist/mygo"
)

type desktopCapabilities struct {
	Desktop      bool `json:"desktop"`
	NativeDialog bool `json:"nativeDialog"`
	Clipboard    bool `json:"clipboard"`
	ExternalOpen bool `json:"externalOpen"`
}

type shellBridge struct{}

func (shellBridge) Capabilities() desktopCapabilities {
	return desktopCapabilities{Desktop: true, NativeDialog: true, Clipboard: true, ExternalOpen: true}
}

func webOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, " \\\t\r\n") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (shellBridge) OpenURL(rawURL string) error {
	if webOrigin(rawURL) == "" {
		return errors.New("only absolute HTTP and HTTPS URLs are allowed")
	}
	return mygo.Shell.OpenExternal(rawURL)
}

func windowOpenHandler(origin string, onOpenSameOrigin func(string) bool) func(mygo.WindowOpenRequest) *mygo.WindowOptions {
	return func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		raw := req.URL
		if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
			raw = origin + raw
		}
		switch webOrigin(raw) {
		case "":
			return nil
		case origin:
			if onOpenSameOrigin != nil && onOpenSameOrigin(raw) {
				return nil
			}
			return &mygo.WindowOptions{
				Title: "TOUKO 预览", Width: 1120, Height: 820,
				Page: mygo.PageOptions{DevTools: mygo.DevToolsDisabled, TrustedOrigins: []string{origin}},
			}
		default:
			go func() {
				if err := mygo.Shell.OpenExternal(raw); err != nil {
					log.Printf("Could not open external URL: %v", err)
				}
			}()
			return nil
		}
	}
}

// Paths are selected by Go, never supplied by the JavaScript bridge.
func openLocalPath(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return mygo.Shell.OpenPath(path)
}
