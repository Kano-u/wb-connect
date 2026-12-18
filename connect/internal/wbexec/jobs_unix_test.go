//go:build unix

package wbexec

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestJobCancelKillsProcessGroup(t *testing.T) {
	s, cfg := newJobTestServer(t, nil)
	created := createJob(t, s, map[string]any{
		"cmd": "sleep 30 & echo $! > child.pid; wait",
	})
	waitJobStatus(t, s, created.ID, jobStatusRunning)
	pidPath := filepath.Join(cfg.Workdir, "child.pid")
	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for {
		raw, err := os.ReadFile(pidPath)
		if err == nil {
			text := strings.TrimSpace(string(raw))
			if childPID, err = strconv.Atoi(text); err == nil && childPID > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("child pid was not written: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	rec := doJSON(t, s, http.MethodPost, "/__jobs/"+created.ID+"/cancel", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel code=%d body=%s", rec.Code, rec.Body.String())
	}
	done := waitJobStatus(t, s, created.ID, jobStatusCancelled)
	if done.ExitCode == nil || *done.ExitCode == 0 {
		t.Fatalf("cancelled job should have a non-zero exit code: %+v", done)
	}

	deadline = time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if err == syscall.ESRCH {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child process %d still alive after cancel (kill 0 err=%v)", childPID, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
