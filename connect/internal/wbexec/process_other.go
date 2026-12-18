//go:build !unix && !windows

package wbexec

import (
	"os"
	"os/exec"
)

func configureProcessGroup(cmd *exec.Cmd) {}

func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func processExitCode(ps *os.ProcessState) int {
	if ps == nil {
		return 1
	}
	code := ps.ExitCode()
	if code < 0 {
		return 1
	}
	return code
}
