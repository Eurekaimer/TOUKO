//go:build unix

package localgit

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCredentialHelperActions(t *testing.T) {
	for _, action := range []string{"store", "erase", "get"} {
		t.Run(action, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if _, err := io.WriteString(w, "test-token\n"); err != nil {
				t.Fatal(err)
			}
			w.Close()
			cmd := exec.Command("sh", "-c", strings.TrimPrefix(credentialHelper, "!")+` "$1"`, "helper", action)
			cmd.Stdin = strings.NewReader("protocol=https\nhost=example.org\n\n")
			cmd.ExtraFiles = []*os.File{r}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if action == "get" {
				if string(out) != "username=x-access-token\npassword=test-token\n" {
					t.Fatalf("get: %q", out)
				}
			} else if remaining, err := io.ReadAll(r); err != nil || string(remaining) != "test-token\n" || len(out) != 0 {
				t.Fatalf("%s consumed the secret or wrote output: %q, %v", action, out, err)
			}
		})
	}
}

func TestProcessGroupCancellation(t *testing.T) {
	// The child signals readiness, then holds the pipe open across exec.
	// EOF proves the child exited too, independent of PID 1's reaping delay.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `(printf R >&3; exec sleep 30) & wait`)
	cmd.ExtraFiles = []*os.File{w}
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	var ready [1]byte
	_, readErr := io.ReadFull(r, ready[:])
	cancel()
	err = cmd.Wait()
	if readErr != nil || ready[0] != 'R' {
		t.Fatalf("child readiness: %v", readErr)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("parent was not killed: %v", err)
	}
	if _, err := r.Read(ready[:]); err != io.EOF {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		t.Fatalf("child survived cancellation: %v", err)
	}
}
