//go:build !linux

package backend

import (
	"os/exec"
	"syscall"
	"time"
)

const execWaitDelay = 5 * time.Second

// runManagedCmd configures process-group cancellation (Setpgid + kill -pgid on
// context cancel) for non-Linux Unix platforms (e.g. macOS).
func runManagedCmd(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = execWaitDelay
	return cmd.Run()
}
