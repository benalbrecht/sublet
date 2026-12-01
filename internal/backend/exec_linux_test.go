//go:build linux

package backend

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestExecRunnerPdeathsigKillsChildOnParentSIGKILL(t *testing.T) {
	if pidFile := os.Getenv("SUBLET_TEST_PDEATHSIG_PIDFILE"); pidFile != "" {
		var r ExecRunner
		_, _ = r.Run(t.Context(), Cmd{
			Name: "sh",
			Args: []string{"-c", "echo $$ > " + pidFile + "; exec sleep 30"},
		})
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	helper := exec.CommandContext(t.Context(), exe, "-test.run=^TestExecRunnerPdeathsigKillsChildOnParentSIGKILL$")
	helper.Env = append(os.Environ(), "SUBLET_TEST_PDEATHSIG_PIDFILE="+pidFile)
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, rErr := os.ReadFile(pidFile); rErr == nil {
			if n, aErr := strconv.Atoi(strings.TrimSpace(string(raw))); aErr == nil && n > 0 {
				childPID = n
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		_ = helper.Process.Kill()
		_ = helper.Wait()
		t.Fatal("timed out waiting for helper to record child pid")
	}

	// Send uncatchable SIGKILL to the helper process; Linux Pdeathsig must kill childPID.
	if err := helper.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = helper.Wait()

	killDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(killDeadline) {
		if err := syscall.Kill(childPID, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("child pid %d survived parent SIGKILL despite Pdeathsig", childPID)
}
