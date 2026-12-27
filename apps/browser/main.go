// Command touko-browser serves the TOUKO gallery to the system browser.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Eurekaimer/TOUKO/internal/buildinfo"
	"github.com/Eurekaimer/TOUKO/internal/webserver"
)

func main() {
	stateDir := flag.String("state-dir", "", "Local workspace directory (default: platform data dir)")
	port := flag.Int("port", 7788, "Loopback HTTP port (0 selects an available port)")
	noOpen := flag.Bool("no-open", false, "Do not automatically open the browser")
	showVersion := flag.Bool("version", false, "Show version and source commit without starting the server")
	flag.Parse()
	if flag.NArg() != 0 || *port < 0 || *port > 65535 {
		fmt.Fprintln(os.Stderr, "usage: touko-browser [--state-dir PATH] [--port 0..65535] [--no-open] [--version]")
		os.Exit(2)
	}
	if *showVersion {
		fmt.Println("touko-browser", buildinfo.String())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := webserver.Run(ctx, webserver.Options{
		StateDir:    *stateDir,
		Port:        *port,
		OpenBrowser: !*noOpen,
		Stdout:      os.Stdout,
		Stderr:      os.Stderr,
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
