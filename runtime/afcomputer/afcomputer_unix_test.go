//go:build unix

package afcomputer_test

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afcomputer"
)

// TestLocalRefusesFIFOs: reading, writing or listing a FIFO with no other
// end fails at once instead of blocking.
func TestLocalRefusesFIFOs(t *testing.T) {
	c, dir := newLocal(t, afcomputer.LocalOptions{})
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	ctx := context.Background()
	done := make(chan [3]error, 1)
	go func() {
		_, rerr := c.ReadFile(ctx, "/pipe")
		werr := c.WriteFile(ctx, "/pipe", []byte("x"))
		_, derr := c.ReadDir(ctx, "/pipe")
		done <- [3]error{rerr, werr, derr}
	}()
	select {
	case errs := <-done:
		if !errors.Is(errs[0], afcomputer.ErrNotRegular) {
			t.Errorf("ReadFile of a FIFO = %v, want ErrNotRegular", errs[0])
		}
		if errs[1] == nil {
			t.Error("WriteFile to a FIFO succeeded")
		}
		if errs[2] == nil {
			t.Error("ReadDir of a FIFO succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a FIFO blocked the file system")
	}
}

// TestShellExitBeforeDeadline: a shell that exits by itself keeps its exit
// code and is not timed out, though a process it left holding the output
// is killed at the deadline.
func TestShellExitBeforeDeadline(t *testing.T) {
	c, _ := newLocal(t, afcomputer.LocalOptions{})
	res, err := c.(afcomputer.Shell).Exec(context.Background(), afcomputer.ExecRequest{Command: "(sleep 5) & exit 3", Timeout: 300 * time.Millisecond})
	if err != nil || res.ExitCode != 3 || res.TimedOut {
		t.Fatalf("Exec = %+v, %v; want exit 3, not timed out", res, err)
	}
}
