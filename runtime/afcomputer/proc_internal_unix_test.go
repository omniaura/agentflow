//go:build unix

package afcomputer

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

// TestKillFinishedGroup: killing a group that is already gone reports the
// process done, which os/exec doesn't turn into an error.
func TestKillFinishedGroup(t *testing.T) {
	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := killProcessGroup(cmd); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("killing a finished group = %v, want os.ErrProcessDone", err)
	}
}

// TestOutcomeWaitDelay: when what a shell started holds its pipes past
// WaitDelay, the shell's exit code stands unless the deadline's kill
// reached it, as on Windows, where only the shell is killed.
func TestOutcomeWaitDelay(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if code, timedOut, err := outcome(exec.ErrWaitDelay, false, cmd.ProcessState, "linux"); err != nil || code != 0 || timedOut {
		t.Errorf("exited by itself: outcome = %d, %v, %v; want 0, not timed out", code, timedOut, err)
	}
	if code, timedOut, err := outcome(exec.ErrWaitDelay, true, cmd.ProcessState, "windows"); err != nil || code != -1 || !timedOut {
		t.Errorf("killed at the deadline: outcome = %d, %v, %v; want -1, timed out", code, timedOut, err)
	}
}
