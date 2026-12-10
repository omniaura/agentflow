//go:build !unix

package afcomputer

import "os/exec"

// setProcessGroup does nothing where process groups aren't available.
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessGroup kills cmd's process only.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
