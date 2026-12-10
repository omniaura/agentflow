//go:build windows

package afcomputer

import (
	"io/fs"
	"os/exec"
	"strconv"
)

// setProcessGroup does nothing on Windows; killProcessGroup kills the
// process tree instead.
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessGroup kills cmd's process and its descendants with taskkill
// /T, as a best effort, then the process itself.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	return cmd.Process.Kill()
}

// openNonblock opens a FIFO or device without waiting for its other end.
const openNonblock = 0

// fileID has no identity to offer here; DirID falls back to the resolved
// path, checked to be inside the root.
func fileID(st fs.FileInfo) (string, bool) { return "", false }
