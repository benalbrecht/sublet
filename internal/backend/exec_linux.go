//go:build linux

package backend

import (
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

const execWaitDelay = 5 * time.Second

// runManagedCmd configures process-group cancellation (Setpgid + kill -pgid on
// context cancel) and Linux Pdeathsig=SIGKILL so a SIGKILLed parent sublet CLI
// cannot orphan direct children (e.g. podman push/pull/build/rmi).
//
// runtime.LockOSThread is held across cmd.Run so Go's scheduler cannot park or
// destroy the spawning OS thread and spuriously trigger PR_SET_PDEATHSIG.
func runManagedCmd(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = execWaitDelay

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return cmd.Run()
}
