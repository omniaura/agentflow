//go:build windows

package afcomputer

import (
	"io/fs"
	"os/exec"
)

// setProcessGroup does nothing on Windows.
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessGroup kills cmd's process through its handle, which can't
// name another process: a PID (taskkill /PID) can, once the command
// exited and Windows reused it. Its descendants are not killed, and may
// outlive a timeout (see Local).
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

// openNonblock opens a FIFO or device without waiting for its other end.
const openNonblock = 0

// fileID has no identity to offer here; DirID falls back to the resolved
// path, checked to be inside the root.
func fileID(st fs.FileInfo) (string, bool) { return "", false }
