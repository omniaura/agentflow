//go:build unix

package afcomputer

import (
	"os/exec"
	"syscall"
)

// setProcessGroup starts cmd in a process group of its own, so a timeout
// kills every process it started.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup kills cmd's process group.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// openNonblock opens a FIFO or device without waiting for its other end.
const openNonblock = syscall.O_NONBLOCK
