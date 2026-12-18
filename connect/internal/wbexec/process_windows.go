//go:build windows

package wbexec

import (
	"os"
	"os/exec"
	"strconv"
)

func configureProcessGroup(cmd *exec.Cmd) {}

func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid > 0 {
		// taskkill /T terminates the whole process tree on Windows; the
		// production target is Unix where a process group is used instead.
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
	}
	_ = cmd.Process.Kill()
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
