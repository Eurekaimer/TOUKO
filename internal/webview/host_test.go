package webview

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/app"
)

func TestHostCloseWithOpenConnections(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		name := "keep-alive"
		if stalled {
			name = "incomplete headers"
		}
		t.Run(name, func(t *testing.T) {
			service, err := app.Open(t.Context(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			host, err := Listen(t.Context(), service, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			addr := strings.TrimPrefix(host.URL, "http://")
			dial := func() net.Conn {
				conn, err := net.DialTimeout("tcp", addr, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
				if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				return conn
			}
			if stalled {
				// Completing a later connection ensures Serve accepted this one.
				if _, err := io.WriteString(dial(), "GET / HTTP/1.1\r\nHost: "); err != nil {
					t.Fatal(err)
				}
			}
			conn := dial()
			if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", addr); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.Close {
				t.Fatal("server did not offer keep-alive")
			}
			start := time.Now()
			host.BeginShutdown()
			if err := host.Close(); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed >= 2*time.Second {
				t.Fatalf("shutdown took %v", elapsed)
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("keep-alive connection: want EOF, got %v", err)
			}
		})
	}
}
