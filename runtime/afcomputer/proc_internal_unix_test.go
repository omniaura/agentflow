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
