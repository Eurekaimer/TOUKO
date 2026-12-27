// Package webserver runs the shared loopback UI without a native window.
package webserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/browser"
	"github.com/Eurekaimer/TOUKO/internal/webview"
)

// Options configures one browser-mode server lifetime. StateDir empty uses the
// normal platform data directory. OpenBrowser controls only opening the default
// handler; the server still runs if that launch fails.
type Options struct {
	StateDir    string
	Port        int
	OpenBrowser bool
	Stdout      io.Writer
	Stderr      io.Writer
	// OpenURL is injectable for tests; nil uses the platform browser launcher.
	OpenURL func(context.Context, string) error
}

// Run owns the Service and loopback Host until ctx ends or the Host stops.
// The CLI serve command and the standalone browser binary call this one path.
func Run(ctx context.Context, opts Options) (err error) {
	if opts.OpenURL == nil {
		opts.OpenURL = browser.Open
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	dir, err := app.StateDir(opts.StateDir)
	if err != nil {
		return err
	}
	service, err := app.Open(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, service.Close()) }()
	host, err := webview.Listen(ctx, service, os.Getenv("GITHUB_TOKEN"), opts.Port)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, host.Close()) }()
	if _, err = fmt.Fprintf(opts.Stdout, "TOUKO Webview: %s\nState: %s\nPress Ctrl+C to stop.\n", host.URL, service.Dir); err != nil {
		return err
	}
	if opts.OpenBrowser {
		if openErr := opts.OpenURL(ctx, host.URL); openErr != nil {
			if _, err := fmt.Fprintf(opts.Stderr, "Could not open browser: %v. Open %s manually; the server is still running.\n", openErr, host.URL); err != nil {
				return err
			}
		}
	}
	return host.Wait(ctx)
}
