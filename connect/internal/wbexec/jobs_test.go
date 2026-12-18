package wbexec

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newJobTestConfig(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		Bind:           "127.0.0.1",
		Port:           0,
		Workdir:        dir,
		Shell:          "/bin/sh",
		DefaultTimeout: 10 * time.Second,
		MaxTimeout:     30 * time.Second,
		MaxOutput:      1024,
		MaxBody:        1024 * 1024,
		MaxUpload:      1024 * 1024,
		JobsDir:        filepath.Join(dir, "jobs"),
		JobTimeout:     30 * time.Second,
		JobMaxTimeout:  time.Hour,
		MaxJobs:        4,
		JobRetention:   100,
	}
	if runtime.GOOS == "windows" {
		cfg.Shell = "sh"
	} else if _, err := os.Stat(cfg.Shell); err != nil {
		t.Skipf("shell %s not available", cfg.Shell)
	}
	return cfg
}

func newJobTestServer(t *testing.T, mutate func(*Config)) (*Server, Config) {
	t.Helper()
	cfg := newJobTestConfig(t)
	if mutate != nil {
		mutate(&cfg)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewServer(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, s.cfg
}

type createJobResponse struct {
	OK     bool   `json:"ok"`
	ID     string `json:"id"`
	Status string `json:"status"`
}

func createJob(t *testing.T, s *Server, payload map[string]any) createJobResponse {
	t.Helper()
	rec := doJSON(t, s, http.MethodPost, "/__jobs", payload, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create job code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp createJobResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || !strings.HasPrefix(resp.ID, "job-") || resp.Status != jobStatusQueued {
		t.Fatalf("unexpected create response: %+v", resp)
	}
	return resp
}

func getJob(t *testing.T, s *Server, id string) (int, jobResponse) {
	t.Helper()
	rec := doJSON(t, s, http.MethodGet, "/__jobs/"+id, nil, nil)
	var resp jobResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, resp
}

func waitJobStatus(t *testing.T, s *Server, id string, want ...string) jobResponse {
	t.Helper()
	wanted := make(map[string]bool, len(want))
	for _, status := range want {
		wanted[status] = true
	}
	deadline := time.Now().Add(8 * time.Second)
	last := jobResponse{}
	for time.Now().Before(deadline) {
		code, resp := getJob(t, s, id)
		if code != http.StatusOK {
			t.Fatalf("get job %s code=%d", id, code)
		}
		last = resp
		if wanted[resp.Status] {
			return resp
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("job %s did not reach %v in time; last=%+v", id, want, last)
	return last
}

func jobLogs(t *testing.T, s *Server, id string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__jobs/"+id+"/logs", nil))
	return rec.Code, rec.Body.String()
}

func TestJobSuccessFullLogsAndHiddenEnv(t *testing.T) {
	s, cfg := newJobTestServer(t, nil)
	payload := map[string]any{
		"cmd": `printf '%s' "$JOB_MARK"`,
		"env": map[string]string{
			"JOB_MARK":  "job-ok",
			"API_TOKEN": "super-secret-token",
		},
	}
	started := time.Now()
	created := createJob(t, s, payload)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("create must return immediately, took %s", elapsed)
	}
	done := waitJobStatus(t, s, created.ID, jobStatusSucceeded)
	if done.ExitCode == nil || *done.ExitCode != 0 || done.TimedOut {
		t.Fatalf("unexpected job result: %+v", done)
	}
	if done.Cwd != cfg.Workdir || done.StartedAt == "" || done.FinishedAt == "" || done.CreatedAt == "" {
		t.Fatalf("missing job metadata: %+v", done)
	}
	if done.DurationMs < 0 || done.OutputPath == "" {
		t.Fatalf("missing duration/output path: %+v", done)
	}
	if _, err := os.Stat(done.OutputPath); err != nil {
		t.Fatalf("output path must exist: %v", err)
	}
	if !strings.HasPrefix(done.OutputPath, cfg.JobsDir) {
		t.Fatalf("output path %q not under jobs dir %q", done.OutputPath, cfg.JobsDir)
	}

	code, body := jobLogs(t, s, created.ID)
	if code != http.StatusOK || body != "job-ok" {
		t.Fatalf("logs code=%d body=%q", code, body)
	}

	// List and detail must never expose request environment variables.
	rec := doJSON(t, s, http.MethodGet, "/__jobs", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list code=%d body=%s", rec.Code, rec.Body.String())
	}
	listBody := rec.Body.String()
	for _, secret := range []string{"super-secret-token", "API_TOKEN"} {
		if strings.Contains(listBody, secret) {
			t.Fatalf("list response leaked %q: %s", secret, listBody)
		}
	}
	var list struct {
		OK    bool      `json:"ok"`
		Jobs  []jobMeta `json:"jobs"`
		Count int       `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if !list.OK || list.Count != 1 || len(list.Jobs) != 1 || list.Jobs[0].ID != created.ID {
		t.Fatalf("unexpected list: %+v", list)
	}
	rec = doJSON(t, s, http.MethodGet, "/__jobs/"+created.ID, nil, nil)
	if strings.Contains(rec.Body.String(), "super-secret-token") || strings.Contains(rec.Body.String(), "API_TOKEN") {
		t.Fatalf("detail response leaked environment: %s", rec.Body.String())
	}

	rec = doJSON(t, s, http.MethodGet, "/__jobs/"+created.ID+"/artifacts", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"artifacts":[]`) {
		t.Fatalf("artifacts code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestJobLogsExceedSyncOutputLimit(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	created := createJob(t, s, map[string]any{
		"cmd": `printf '%02000d' 0 | tr 0 x`,
	})
	waitJobStatus(t, s, created.ID, jobStatusSucceeded)
	code, body := jobLogs(t, s, created.ID)
	if code != http.StatusOK {
		t.Fatalf("logs code=%d", code)
	}
	if len(body) != 2000 || strings.Trim(body, "x") != "" {
		t.Fatalf("expected full 2000-byte log, got %d bytes", len(body))
	}
}

func TestJobFailureAndStderr(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	created := createJob(t, s, map[string]any{"cmd": "printf oops >&2; exit 7"})
	done := waitJobStatus(t, s, created.ID, jobStatusFailed)
	if done.ExitCode == nil || *done.ExitCode != 7 || done.TimedOut {
		t.Fatalf("unexpected failure metadata: %+v", done)
	}
	code, body := jobLogs(t, s, created.ID)
	if code != http.StatusOK || body != "oops" {
		t.Fatalf("logs code=%d body=%q", code, body)
	}
}

func TestJobTimeout(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	created := createJob(t, s, map[string]any{
		"cmd":     "sleep 5",
		"timeout": 0.2,
	})
	done := waitJobStatus(t, s, created.ID, jobStatusTimedOut)
	if done.ExitCode == nil || *done.ExitCode != 124 || !done.TimedOut {
		t.Fatalf("unexpected timeout metadata: %+v", done)
	}
	if done.DurationMs > 4000 {
		t.Fatalf("timeout took too long: %dms", done.DurationMs)
	}
}

func TestJobCancelRunningAndQueued(t *testing.T) {
	s, cfg := newJobTestServer(t, func(cfg *Config) { cfg.MaxJobs = 1 })

	running := createJob(t, s, map[string]any{"cmd": "touch cancel-marker; exec sleep 30"})
	waitJobStatus(t, s, running.ID, jobStatusRunning)
	marker := filepath.Join(cfg.Workdir, "cancel-marker")
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not start sleep in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	queued := createJob(t, s, map[string]any{"cmd": "printf never"})

	// Cancel the queued job first: it must never run.
	rec := doJSON(t, s, http.MethodPost, "/__jobs/"+queued.ID+"/cancel", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel queued code=%d body=%s", rec.Code, rec.Body.String())
	}
	var cancelled jobResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &cancelled); err != nil {
		t.Fatal(err)
	}
	if cancelled.Status != jobStatusCancelled || cancelled.ExitCode != nil {
		t.Fatalf("unexpected queued cancel response: %+v", cancelled)
	}
	code, _ := getJob(t, s, queued.ID)
	if code != http.StatusOK {
		t.Fatalf("cancelled queued job should still be readable, code=%d", code)
	}
	if logsCode, logsBody := jobLogs(t, s, queued.ID); logsCode != http.StatusOK || logsBody != "" {
		t.Fatalf("queued cancel log code=%d body=%q", logsCode, logsBody)
	}

	// Cancel the running job after the queue slot is free.
	started := time.Now()
	rec = doJSON(t, s, http.MethodPost, "/__jobs/"+running.ID+"/cancel", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel running code=%d body=%s", rec.Code, rec.Body.String())
	}
	if elapsed := time.Since(started); elapsed > 6*time.Second {
		t.Fatalf("cancel took too long: %s", elapsed)
	}
	var resp jobResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != jobStatusCancelled || resp.ExitCode == nil || *resp.ExitCode == 0 {
		t.Fatalf("unexpected running cancel response: %+v", resp)
	}
	// Cancelling again is idempotent; cancelling a succeeded job is a conflict.
	rec = doJSON(t, s, http.MethodPost, "/__jobs/"+running.ID+"/cancel", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("second cancel code=%d body=%s", rec.Code, rec.Body.String())
	}
	done := createJob(t, s, map[string]any{"cmd": "printf done"})
	waitJobStatus(t, s, done.ID, jobStatusSucceeded)
	rec = doJSON(t, s, http.MethodPost, "/__jobs/"+done.ID+"/cancel", nil, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("cancel finished job code=%d want 409 body=%s", rec.Code, rec.Body.String())
	}
}

func TestJobConcurrencyAndRetention(t *testing.T) {
	s, _ := newJobTestServer(t, func(cfg *Config) {
		cfg.MaxJobs = 1
		cfg.JobRetention = 2
	})
	first := createJob(t, s, map[string]any{"cmd": "sleep 0.3; printf first"})
	waitJobStatus(t, s, first.ID, jobStatusRunning)
	second := createJob(t, s, map[string]any{"cmd": "printf second"})
	_, secondState := getJob(t, s, second.ID)
	if secondState.Status != jobStatusQueued {
		t.Fatalf("second job should queue behind max_jobs=1, got %s", secondState.Status)
	}
	waitJobStatus(t, s, first.ID, jobStatusSucceeded)
	waitJobStatus(t, s, second.ID, jobStatusSucceeded)

	_, firstMeta := getJob(t, s, first.ID)
	firstPath := firstMeta.OutputPath
	third := createJob(t, s, map[string]any{"cmd": "printf third"})
	waitJobStatus(t, s, third.ID, jobStatusSucceeded)

	// Oldest finished job is pruned once terminal jobs exceed retention=2.
	if code, _ := getJob(t, s, first.ID); code != http.StatusNotFound {
		t.Fatalf("oldest job should be pruned, code=%d", code)
	}
	if _, err := os.Stat(firstPath); !os.IsNotExist(err) {
		t.Fatalf("pruned job directory should be removed: %v", err)
	}
	rec := doJSON(t, s, http.MethodGet, "/__jobs", nil, nil)
	var list struct {
		Jobs []jobMeta `json:"jobs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Jobs) != 2 {
		t.Fatalf("expected 2 retained jobs, got %d: %+v", len(list.Jobs), list.Jobs)
	}
}

func TestJobPersistenceAndUnknownRecovery(t *testing.T) {
	cfg := newJobTestConfig(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s1, err := NewServer(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	created := createJob(t, s1, map[string]any{"cmd": "printf persisted"})
	waitJobStatus(t, s1, created.ID, jobStatusSucceeded)
	s1.Close()

	// Simulate jobs that were queued/running when the service died.
	for _, item := range []struct{ id, status string }{
		{"job-stuckrunning", jobStatusRunning},
		{"job-stuckqueued", jobStatusQueued},
	} {
		dir := filepath.Join(cfg.JobsDir, item.id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		meta := jobMeta{
			ID:         item.id,
			Command:    "sleep 99",
			Cwd:        cfg.Workdir,
			Timeout:    60,
			Status:     item.status,
			CreatedAt:  jobNow(),
			StartedAt:  jobNow(),
			OutputPath: filepath.Join(dir, "output.log"),
		}
		raw, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	s2, err := NewServer(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	_, recovered := getJob(t, s2, created.ID)
	if recovered.Status != jobStatusSucceeded || recovered.ExitCode == nil || *recovered.ExitCode != 0 {
		t.Fatalf("completed job metadata lost after restart: %+v", recovered)
	}
	code, body := jobLogs(t, s2, created.ID)
	if code != http.StatusOK || body != "persisted" {
		t.Fatalf("completed job log lost after restart: code=%d body=%q", code, body)
	}
	for _, id := range []string{"job-stuckrunning", "job-stuckqueued"} {
		code, resp := getJob(t, s2, id)
		if code != http.StatusOK || resp.Status != jobStatusUnknown {
			t.Fatalf("%s should become unknown after restart, code=%d resp=%+v", id, code, resp)
		}
		if resp.FinishedAt == "" || resp.Error == "" || resp.ExitCode != nil {
			t.Fatalf("%s unknown metadata incomplete: %+v", id, resp)
		}
		raw, err := os.ReadFile(filepath.Join(cfg.JobsDir, id, "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		var stored jobMeta
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status != jobStatusUnknown {
			t.Fatalf("%s status was not persisted as unknown: %s", id, stored.Status)
		}
	}
	if code, body := jobLogs(t, s2, "job-stuckrunning"); code != http.StatusOK || body != "partial" {
		t.Fatalf("unknown job log should remain readable: code=%d body=%q", code, body)
	}
}

func TestJobRequestValidationAndToken(t *testing.T) {
	s, _ := newJobTestServer(t, func(cfg *Config) {
		cfg.JobMaxTimeout = 30 * time.Second
		cfg.Token = "job-secret"
	})
	auth := map[string]string{"X-Exec-Token": "job-secret"}

	if rec := doJSON(t, s, http.MethodPost, "/__jobs", map[string]any{"cmd": "true"}, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token code=%d want 401", rec.Code)
	}
	if rec := doJSON(t, s, http.MethodGet, "/__jobs", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("list missing token code=%d want 401", rec.Code)
	}

	cases := []struct {
		name string
		body string
		code int
	}{
		{"empty body", ``, http.StatusBadRequest},
		{"invalid json", `{`, http.StatusBadRequest},
		{"missing cmd", `{}`, http.StatusBadRequest},
		{"empty cmd", `{"cmd":"  "}`, http.StatusBadRequest},
		{"bad cwd", `{"cmd":"true","cwd":"definitely-missing-dir"}`, http.StatusBadRequest},
		{"bad timeout", `{"cmd":"true","timeout":0}`, http.StatusBadRequest},
		{"timeout too large", `{"cmd":"true","timeout":31}`, http.StatusBadRequest},
		{"bad env", `{"cmd":"true","env":{"A":1}}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/__jobs", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Exec-Token", "job-secret")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("%s: code=%d want %d body=%s", tc.name, rec.Code, tc.code, rec.Body.String())
		}
	}

	rec := doJSON(t, s, http.MethodGet, "/__jobs/job-doesnotexist", nil, auth)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing job detail code=%d", rec.Code)
	}
	rec = doJSON(t, s, http.MethodPost, "/__jobs/job-doesnotexist/cancel", nil, auth)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing job cancel code=%d", rec.Code)
	}
	rec = doJSON(t, s, http.MethodGet, "/__jobs", nil, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("list with token code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, s, http.MethodPost, "/__jobs", map[string]any{"cmd": "true"}, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("create with token code=%d body=%s", rec.Code, rec.Body.String())
	}
	var created createJobResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	rec = doJSON(t, s, http.MethodPost, "/__jobs/"+created.ID, map[string]any{"cmd": "true"}, auth)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST job detail code=%d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = doJSON(t, s, http.MethodGet, "/__jobs/"+created.ID+"/cancel", nil, auth)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("GET cancel code=%d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = doJSON(t, s, http.MethodGet, "/__jobs/"+created.ID+"/logs", nil, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("logs with token code=%d body=%s", rec.Code, rec.Body.String())
	}
	// The alias prefix works as well.
	rec = doJSON(t, s, http.MethodGet, "/jobs/"+created.ID, nil, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("alias detail code=%d body=%s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if meta, ok := s.jobs.get(created.ID); ok && meta.terminal() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestJobValidationInNewServer(t *testing.T) {
	cfg := newJobTestConfig(t)
	cfg.JobsDir = ""
	cfg.JobTimeout = 0
	cfg.JobMaxTimeout = 0
	cfg.MaxJobs = 0
	cfg.JobRetention = 0
	cfg.ArtifactRetention = 0
	cfg.PacksDir = ""
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewServer(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.cfg.JobTimeout != time.Hour || s.cfg.JobMaxTimeout != time.Hour ||
		s.cfg.MaxJobs != 4 || s.cfg.JobRetention != 100 || s.cfg.JobsDir == "" ||
		s.cfg.ArtifactRetention != 20 || s.cfg.PacksDir == "" {
		t.Fatalf("defaults not applied: %+v", s.cfg)
	}
}
