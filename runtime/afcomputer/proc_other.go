//go:build !unix && !windows

package afcomputer

import "os/exec"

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
