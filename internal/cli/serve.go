package cli

import (
	"github.com/Eurekaimer/TOUKO/internal/webserver"
	"github.com/spf13/cobra"
)

// serveCommand keeps the process alive through the shared browser-mode core;
// webserver.Run owns and closes the Service only after all HTTP handlers have
// stopped, including an interrupted publication.
func (r *runtime) serveCommand() *cobra.Command {
	var port int
	var noOpen bool
	cmd := &cobra.Command{Use: "serve", Short: "Serve the local TOUKO gallery in a browser", Args: arguments(cobra.NoArgs), RunE: func(cmd *cobra.Command, args []string) (err error) {
		if r.json {
			return usage("serve is an interactive server; omit --json")
		}
		if port < 0 || port > 65535 {
			return usage("--port must be between 0 and 65535")
		}
		return webserver.Run(cmd.Context(), webserver.Options{
			StateDir:    r.stateDir,
			Port:        port,
			OpenBrowser: !noOpen,
			Stdout:      r.stdout,
			Stderr:      r.stderr,
		})
	}}
	cmd.Flags().IntVar(&port, "port", 7788, "Loopback HTTP port (0 selects an available port)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "Do not automatically open the browser")
	return cmd
}
