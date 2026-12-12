//go:build unix

package localgit

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcessGroup isolates Git and its child helpers (such as
// git-remote-https) into their own process group so context cancellation kills
// the entire subtree and never leaves hanging orphan processes behind.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
}
