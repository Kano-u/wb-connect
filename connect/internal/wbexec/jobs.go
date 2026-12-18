package wbexec

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	jobStatusQueued    = "queued"
	jobStatusRunning   = "running"
	jobStatusSucceeded = "succeeded"
	jobStatusFailed    = "failed"
	jobStatusTimedOut  = "timed_out"
	jobStatusCancelled = "cancelled"
	jobStatusUnknown   = "unknown"
)

type jobMeta struct {
	ID             string        `json:"id"`
	Command        string        `json:"cmd"`
	Cwd            string        `json:"cwd"`
	Timeout        float64       `json:"timeout_s"`
	Status         string        `json:"status"`
	ExitCode       *int          `json:"exit_code"`
	TimedOut       bool          `json:"timed_out"`
	CreatedAt      string        `json:"created_at"`
	StartedAt      string        `json:"started_at,omitempty"`
	FinishedAt     string        `json:"finished_at,omitempty"`
	DurationMs     int64         `json:"duration_ms"`
	OutputPath     string        `json:"output_path"`
	Error          string        `json:"error,omitempty"`
	Artifacts      []jobArtifact `json:"artifacts,omitempty"`
	ArtifactErrors []string      `json:"artifact_errors,omitempty"`
}

func (m jobMeta) terminal() bool {
	switch m.Status {
	case jobStatusSucceeded, jobStatusFailed, jobStatusTimedOut, jobStatusCancelled, jobStatusUnknown:
		return true
	default:
		return false
	}
}

type jobState struct {
	meta          jobMeta
	env           map[string]string
	timeout       time.Duration
	dir           string
	logPath       string
	artifactSpecs []resolvedArtifactSpec

	cancelCh   chan struct{}
	cancelOnce sync.Once
	done       chan struct{}
	doneOnce   sync.Once
	startedAt  time.Time
}

func (j *jobState) closeDone() {
	j.doneOnce.Do(func() { close(j.done) })
}

// synchronizedWriter lets stdout and stderr share one log file via the
// os/exec pipe copier without concurrent Write calls racing on Windows.
type synchronizedWriter struct {
	mu  sync.Mutex
	f   *os.File
	err error
}

func (w *synchronizedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.f.Write(p)
	if err != nil {
		w.err = err
	}
	return n, err
}

type jobManager struct {
	cfg Config
	log *slog.Logger

	mu      sync.Mutex
	jobs    map[string]*jobState
	queue   []*jobState
	running int
	closing bool
	wg      sync.WaitGroup
}

func jobNow() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func jobTimeBefore(a, b string) bool {
	if a == b {
		return false
	}
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		if !ta.Equal(tb) {
			return ta.Before(tb)
		}
	}
	return a < b
}

func intPtr(v int) *int { return &v }

func validJobID(id string) bool {
	if len(id) < 5 || len(id) > 128 {
		return false
	}
	if id[:4] != "job-" {
		return false
	}
	for _, r := range id[4:] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func newJobID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "job-" + hex.EncodeToString(buf), nil
}

func newJobManager(cfg Config, logger *slog.Logger) (*jobManager, error) {
	if err := os.MkdirAll(cfg.JobsDir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create jobs directory: %w", err)
	}
	m := &jobManager{
		cfg:  cfg,
		log:  logger,
		jobs: make(map[string]*jobState),
	}
	entries, err := os.ReadDir(cfg.JobsDir)
	if err != nil {
		return nil, fmt.Errorf("cannot read jobs directory: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !validJobID(entry.Name()) {
			continue
		}
		dir := filepath.Join(cfg.JobsDir, entry.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
		if err != nil {
			logger.Warn("ignoring job without readable metadata", "dir", dir, "err", err)
			continue
		}
		var meta jobMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			logger.Warn("ignoring job with invalid metadata", "dir", dir, "err", err)
			continue
		}
		meta.ID = entry.Name()
		meta.OutputPath = filepath.Join(dir, "output.log")
		if !meta.terminal() {
			// We do not know whether the old process group is still alive after
			// a crash or forced restart, so never pretend the job is resumable.
			meta.Status = jobStatusUnknown
			meta.FinishedAt = jobNow()
			meta.Error = "service restarted before job completed"
			meta.ExitCode = nil
			meta.TimedOut = false
		}
		j := &jobState{
			meta:     meta,
			dir:      dir,
			logPath:  meta.OutputPath,
			cancelCh: make(chan struct{}),
			done:     make(chan struct{}),
		}
		if meta.terminal() {
			j.closeDone()
		}
		m.jobs[meta.ID] = j
		if meta.Status == jobStatusUnknown {
			if err := m.saveLocked(j); err != nil {
				logger.Warn("cannot persist recovered job metadata", "id", meta.ID, "err", err)
			}
		}
	}
	m.pruneLocked()
	m.pruneArtifactsLocked()
	return m, nil
}

func (m *jobManager) saveLocked(j *jobState) error {
	data, err := json.MarshalIndent(j.meta, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := filepath.Join(j.dir, "meta.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (m *jobManager) create(command, cwd string, timeout time.Duration, env map[string]string, artifactSpecs []resolvedArtifactSpec) (jobMeta, error) {
	var id string
	var dir string
	for attempt := 0; attempt < 5; attempt++ {
		candidate, err := newJobID()
		if err != nil {
			return jobMeta{}, fmt.Errorf("cannot generate job id: %w", err)
		}
		candidateDir := filepath.Join(m.cfg.JobsDir, candidate)
		if err := os.Mkdir(candidateDir, 0o700); err == nil {
			id = candidate
			dir = candidateDir
			break
		} else if !os.IsExist(err) {
			return jobMeta{}, fmt.Errorf("cannot create job directory: %w", err)
		}
	}
	if id == "" {
		return jobMeta{}, fmt.Errorf("cannot allocate a unique job id")
	}
	logPath := filepath.Join(dir, "output.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return jobMeta{}, fmt.Errorf("cannot create job log: %w", err)
	}
	_ = logFile.Close()

	meta := jobMeta{
		ID:         id,
		Command:    command,
		Cwd:        cwd,
		Timeout:    timeout.Seconds(),
		Status:     jobStatusQueued,
		CreatedAt:  jobNow(),
		OutputPath: logPath,
	}
	j := &jobState{
		meta:          meta,
		env:           env,
		timeout:       timeout,
		dir:           dir,
		logPath:       logPath,
		artifactSpecs: artifactSpecs,
		cancelCh:      make(chan struct{}),
		done:          make(chan struct{}),
	}

	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		_ = os.RemoveAll(dir)
		return jobMeta{}, apiErr(http.StatusServiceUnavailable, "server is shutting down")
	}
	if err := m.saveLocked(j); err != nil {
		m.mu.Unlock()
		_ = os.RemoveAll(dir)
		return jobMeta{}, fmt.Errorf("cannot persist job metadata: %w", err)
	}
	m.jobs[id] = j
	m.queue = append(m.queue, j)
	response := j.meta
	m.pruneLocked()
	m.dispatchLocked()
	m.mu.Unlock()
	return response, nil
}

func (m *jobManager) get(id string) (jobMeta, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return jobMeta{}, false
	}
	return j.meta, true
}

func (m *jobManager) list() []jobMeta {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]jobMeta, 0, len(m.jobs))
	for _, j := range m.jobs {
		out = append(out, j.meta)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return jobTimeBefore(out[j].CreatedAt, out[i].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

func (m *jobManager) dispatchLocked() {
	if m.closing {
		return
	}
	for m.running < m.cfg.MaxJobs && len(m.queue) > 0 {
		j := m.queue[0]
		m.queue = m.queue[1:]
		if j.meta.Status != jobStatusQueued {
			continue
		}
		m.running++
		m.wg.Add(1)
		go m.runJob(j)
	}
}

func (m *jobManager) runJob(j *jobState) {
	defer m.wg.Done()

	m.mu.Lock()
	if m.closing || j.meta.Status != jobStatusQueued {
		if j.meta.Status == jobStatusQueued {
			j.meta.Status = jobStatusCancelled
			j.meta.FinishedAt = jobNow()
			j.closeDone()
			_ = m.saveLocked(j)
		}
		m.running--
		m.dispatchLocked()
		m.mu.Unlock()
		return
	}
	j.meta.Status = jobStatusRunning
	j.meta.StartedAt = jobNow()
	j.startedAt = time.Now()
	if err := m.saveLocked(j); err != nil {
		m.log.Warn("cannot persist running job metadata", "id", j.meta.ID, "err", err)
	}
	command, cwd := j.meta.Command, j.meta.Cwd
	timeout, env := j.timeout, j.env
	j.env = nil
	logPath := j.logPath
	started := j.startedAt
	m.mu.Unlock()

	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		m.finishJob(j, jobStatusFailed, intPtr(1), false, fmt.Sprintf("cannot open job log: %v", err), started, nil, nil)
		return
	}
	cmd := shellCommand(m.cfg.Shell, command, cwd, env)
	logWriter := &synchronizedWriter{f: logFile}
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		m.finishJob(j, jobStatusFailed, intPtr(1), false, fmt.Sprintf("failed to start shell: %v", err), started, nil, nil)
		return
	}
	outcome := waitCommand(cmd, timeout, j.cancelCh)
	_ = logFile.Close()

	status := jobStatusFailed
	switch {
	case outcome.Cancelled:
		status = jobStatusCancelled
	case outcome.TimedOut:
		status = jobStatusTimedOut
	case outcome.ExitCode == 0:
		status = jobStatusSucceeded
	}
	errMsg := ""
	if outcome.WaitErr != nil && cmd.ProcessState == nil {
		errMsg = outcome.WaitErr.Error()
	}
	var artifacts []jobArtifact
	var artifactErrors []string
	if status == jobStatusSucceeded {
		artifacts, artifactErrors = collectJobArtifacts(j.artifactSpecs, j.dir)
	}
	m.finishJob(j, status, intPtr(outcome.ExitCode), outcome.TimedOut, errMsg, started, artifacts, artifactErrors)
}

func (m *jobManager) finishJob(j *jobState, status string, exitCode *int, timedOut bool, errMsg string, started time.Time, artifacts []jobArtifact, artifactErrors []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j.meta.Status = status
	j.meta.ExitCode = exitCode
	j.meta.TimedOut = timedOut
	j.meta.Error = errMsg
	j.meta.Artifacts = artifacts
	j.meta.ArtifactErrors = artifactErrors
	j.meta.FinishedAt = jobNow()
	j.meta.DurationMs = time.Since(started).Milliseconds()
	if err := m.saveLocked(j); err != nil {
		m.log.Warn("cannot persist finished job metadata", "id", j.meta.ID, "err", err)
	}
	if m.running > 0 {
		m.running--
	}
	j.closeDone()
	m.pruneLocked()
	m.pruneArtifactsLocked()
	m.dispatchLocked()
}

func (m *jobManager) cancel(id string) (jobMeta, error) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return jobMeta{}, apiErr(http.StatusNotFound, "job not found: %s", id)
	}
	switch j.meta.Status {
	case jobStatusQueued:
		j.meta.Status = jobStatusCancelled
		j.meta.FinishedAt = jobNow()
		j.meta.DurationMs = 0
		j.cancelOnce.Do(func() { close(j.cancelCh) })
		if err := m.saveLocked(j); err != nil {
			m.log.Warn("cannot persist cancelled job metadata", "id", j.meta.ID, "err", err)
		}
		j.closeDone()
		meta := j.meta
		m.pruneLocked()
		m.dispatchLocked()
		m.mu.Unlock()
		return meta, nil
	case jobStatusRunning:
		j.cancelOnce.Do(func() { close(j.cancelCh) })
		done := j.done
		m.mu.Unlock()
		select {
		case <-done:
			m.mu.Lock()
			meta := j.meta
			m.mu.Unlock()
			return meta, nil
		case <-time.After(10 * time.Second):
			return jobMeta{}, apiErr(http.StatusGatewayTimeout, "cancel requested but job did not stop in time")
		}
	case jobStatusCancelled:
		meta := j.meta
		m.mu.Unlock()
		return meta, nil
	default:
		meta := j.meta
		m.mu.Unlock()
		return jobMeta{}, apiErr(http.StatusConflict, "job already finished with status %s", meta.Status)
	}
}

func (m *jobManager) pruneLocked() {
	terminal := make([]*jobState, 0, len(m.jobs))
	for _, j := range m.jobs {
		if j.meta.terminal() {
			terminal = append(terminal, j)
		}
	}
	excess := len(terminal) - m.cfg.JobRetention
	if excess <= 0 {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		ci, cj := terminal[i].meta.CreatedAt, terminal[j].meta.CreatedAt
		if ci != cj {
			return jobTimeBefore(ci, cj)
		}
		return terminal[i].meta.ID < terminal[j].meta.ID
	})
	for _, j := range terminal[:excess] {
		delete(m.jobs, j.meta.ID)
		if err := os.RemoveAll(j.dir); err != nil {
			m.log.Warn("cannot remove expired job directory", "id", j.meta.ID, "err", err)
		}
	}
}

func (m *jobManager) pruneArtifactsLocked() {
	limit := m.cfg.ArtifactRetention
	if limit <= 0 {
		return
	}
	withArtifacts := make([]*jobState, 0, len(m.jobs))
	for _, j := range m.jobs {
		if j.meta.terminal() && len(j.meta.Artifacts) > 0 {
			withArtifacts = append(withArtifacts, j)
		}
	}
	if len(withArtifacts) <= limit {
		return
	}
	sort.Slice(withArtifacts, func(i, j int) bool {
		ci, cj := withArtifacts[i].meta.CreatedAt, withArtifacts[j].meta.CreatedAt
		if ci != cj {
			return jobTimeBefore(cj, ci)
		}
		return withArtifacts[i].meta.ID > withArtifacts[j].meta.ID
	})
	for _, j := range withArtifacts[limit:] {
		if err := os.RemoveAll(filepath.Join(j.dir, "artifacts")); err != nil {
			m.log.Warn("cannot remove expired job artifacts", "id", j.meta.ID, "err", err)
		}
		j.meta.Artifacts = nil
		if err := m.saveLocked(j); err != nil {
			m.log.Warn("cannot persist pruned job artifacts", "id", j.meta.ID, "err", err)
		}
	}
}

func (m *jobManager) close() {
	m.mu.Lock()
	m.closing = true
	for _, j := range m.jobs {
		switch j.meta.Status {
		case jobStatusQueued:
			j.meta.Status = jobStatusCancelled
			j.meta.FinishedAt = jobNow()
			j.cancelOnce.Do(func() { close(j.cancelCh) })
			j.closeDone()
			_ = m.saveLocked(j)
		case jobStatusRunning:
			j.cancelOnce.Do(func() { close(j.cancelCh) })
		}
	}
	m.queue = nil
	m.mu.Unlock()
	m.wg.Wait()
}
