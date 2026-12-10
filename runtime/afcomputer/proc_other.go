//go:build !unix && !windows

package afcomputer

import (
	"io/fs"
	"os/exec"
)

// setProcessGroup does nothing where process groups aren't available.
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessGroup kills cmd's process only: on these platforms a
// command's descendants may outlive its timeout (see Local).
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
