package wbexec

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

type truncationInfo struct {
	Stdout bool `json:"stdout"`
	Stderr bool `json:"stderr"`
}

type execResult struct {
	OK        bool           `json:"ok"`
	ExitCode  int            `json:"exit_code"`
	Stdout    string         `json:"stdout"`
	Stderr    string         `json:"stderr"`
	TimedOut  bool           `json:"timed_out"`
	Truncated truncationInfo `json:"truncated"`
	Cwd       string         `json:"cwd"`
	Duration  int64          `json:"duration_ms"`
}

func mergeEnv(extra map[string]string) []string {
	envMap := make(map[string]string, len(os.Environ())+len(extra)+1)
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			envMap[k] = v
		}
	}
	if _, ok := envMap["TERM"]; !ok {
		envMap["TERM"] = "dumb"
	}
	for k, v := range extra {
		envMap[k] = v
	}
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

func readLimited(file *os.File, limit int64) (string, bool, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", false, err
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return "", false, err
	}
	truncated := int64(len(data)) > limit
	if truncated {
		data = data[:limit]
	}
	return string(bytes.ToValidUTF8(data, []byte("\uFFFD"))), truncated, nil
}

func (s *Server) runCommand(command, cwd string, timeout time.Duration, envExtra map[string]string) (execResult, error) {
	outFile, err := os.CreateTemp("", "wbexec-out-*")
	if err != nil {
		return execResult{}, err
	}
	outPath := outFile.Name()
	defer func() {
		outFile.Close()
		os.Remove(outPath)
	}()
	errFile, err := os.CreateTemp("", "wbexec-err-*")
	if err != nil {
		return execResult{}, err
	}
	errPath := errFile.Name()
	defer func() {
		errFile.Close()
		os.Remove(errPath)
	}()

	started := time.Now()
	timedOut := false
	cmd := exec.Command(s.cfg.Shell, "-lc", command)
	cmd.Dir = cwd
	cmd.Env = mergeEnv(envExtra)
	cmd.Stdin = nil
	cmd.Stdout = outFile
	cmd.Stderr = errFile
	configureProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		return execResult{}, apiErr(500, "failed to start shell: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-timer.C:
		timedOut = true
		killProcessTree(cmd)
		select {
		case waitErr = <-waitCh:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			waitErr = <-waitCh
		}
	}

	exitCode := 0
	if timedOut {
		exitCode = 124
	} else if cmd.ProcessState != nil {
		exitCode = processExitCode(cmd.ProcessState)
	} else if waitErr != nil {
		exitCode = 1
	}
	if exitCode < 0 {
		exitCode = 128 + -exitCode
	}
	if !timedOut && waitErr != nil && cmd.ProcessState == nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			return execResult{}, apiErr(500, "command failed to run: %v", waitErr)
		}
	}

	stdout, stdoutTruncated, err := readLimited(outFile, s.cfg.MaxOutput)
	if err != nil {
		return execResult{}, err
	}
	stderr, stderrTruncated, err := readLimited(errFile, s.cfg.MaxOutput)
	if err != nil {
		return execResult{}, err
	}
	if exitCode > 255 {
		exitCode = 255
	}
	return execResult{
		OK:        !timedOut && exitCode == 0,
		ExitCode:  exitCode,
		Stdout:    stdout,
		Stderr:    stderr,
		TimedOut:  timedOut,
		Truncated: truncationInfo{Stdout: stdoutTruncated, Stderr: stderrTruncated},
		Cwd:       cwd,
		Duration:  time.Since(started).Milliseconds(),
	}, nil
}
