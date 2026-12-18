package wbexec

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type jobResponse struct {
	OK             bool          `json:"ok"`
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
	Artifacts      []jobArtifact `json:"artifacts"`
	ArtifactErrors []string      `json:"artifact_errors,omitempty"`
}

func jobResponseFrom(meta jobMeta) jobResponse {
	artifacts := meta.Artifacts
	if artifacts == nil {
		artifacts = []jobArtifact{}
	}
	return jobResponse{
		OK:             true,
		ID:             meta.ID,
		Command:        meta.Command,
		Cwd:            meta.Cwd,
		Timeout:        meta.Timeout,
		Status:         meta.Status,
		ExitCode:       meta.ExitCode,
		TimedOut:       meta.TimedOut,
		CreatedAt:      meta.CreatedAt,
		StartedAt:      meta.StartedAt,
		FinishedAt:     meta.FinishedAt,
		DurationMs:     meta.DurationMs,
		OutputPath:     meta.OutputPath,
		Error:          meta.Error,
		Artifacts:      artifacts,
		ArtifactErrors: meta.ArtifactErrors,
	}
}

func isJobsPath(path string) bool {
	return path == "/__jobs" || path == "/jobs" ||
		strings.HasPrefix(path, "/__jobs/") || strings.HasPrefix(path, "/jobs/")
}

func jobsRest(path string) string {
	for _, prefix := range []string{"/__jobs", "/jobs"} {
		if path == prefix {
			return ""
		}
		if strings.HasPrefix(path, prefix+"/") {
			return strings.TrimPrefix(path, prefix+"/")
		}
	}
	return ""
}

func (s *Server) methodNotAllowed(w http.ResponseWriter, r *http.Request, allow string) {
	w.Header().Set("Allow", allow)
	s.sendJSON(w, r, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
}

func (s *Server) routeJobs(w http.ResponseWriter, r *http.Request, path string) {
	if err := s.checkToken(r); err != nil {
		s.handleError(w, r, err)
		return
	}
	rest := jobsRest(path)
	if rest == "" {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			jobs := s.jobs.list()
			s.sendJSON(w, r, http.StatusOK, map[string]any{"ok": true, "jobs": jobs, "count": len(jobs)})
		case http.MethodPost:
			meta, err := s.handleJobCreate(r)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			s.sendJSON(w, r, http.StatusOK, map[string]any{
				"ok":     true,
				"id":     meta.ID,
				"status": meta.Status,
			})
		default:
			s.methodNotAllowed(w, r, "GET, HEAD, POST")
		}
		return
	}

	parts := strings.Split(rest, "/")
	if parts[0] == "" {
		s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"})
		return
	}
	id := parts[0]
	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			meta, ok := s.jobs.get(id)
			if !ok {
				s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "job not found: " + id})
				return
			}
			s.sendJSON(w, r, http.StatusOK, jobResponseFrom(meta))
		default:
			s.methodNotAllowed(w, r, "GET, HEAD")
		}
		return
	}

	if len(parts) > 2 && parts[1] != "artifacts" {
		s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"})
		return
	}

	switch parts[1] {
	case "logs":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.methodNotAllowed(w, r, "GET, HEAD")
			return
		}
		s.handleJobLogs(w, r, id)
	case "cancel":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, "POST")
			return
		}
		meta, err := s.jobs.cancel(id)
		if err != nil {
			s.handleError(w, r, err)
			return
		}
		s.sendJSON(w, r, http.StatusOK, jobResponseFrom(meta))
	case "artifacts":
		if len(parts) > 2 {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				s.methodNotAllowed(w, r, "GET, HEAD")
				return
			}
			s.handleJobArtifactDownload(w, r, id, strings.Join(parts[2:], "/"))
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.methodNotAllowed(w, r, "GET, HEAD")
			return
		}
		meta, ok := s.jobs.get(id)
		if !ok {
			s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "job not found: " + id})
			return
		}
		artifacts := meta.Artifacts
		if artifacts == nil {
			artifacts = []jobArtifact{}
		}
		s.sendJSON(w, r, http.StatusOK, map[string]any{
			"ok":        true,
			"id":        id,
			"artifacts": artifacts,
		})
	default:
		s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"})
	}
}

func (s *Server) handleJobArtifactDownload(w http.ResponseWriter, r *http.Request, id, name string) {
	meta, ok := s.jobs.get(id)
	if !ok {
		s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "job not found: " + id})
		return
	}
	found := false
	for _, artifact := range meta.Artifacts {
		if artifact.Name == name {
			found = true
			break
		}
	}
	if !found {
		s.sendJSON(w, r, http.StatusNotFound, map[string]any{
			"ok": false, "error": "artifact not found: " + name,
		})
		return
	}
	root := ""
	if meta.OutputPath != "" {
		root = filepath.Join(filepath.Dir(meta.OutputPath), "artifacts")
	}
	path, valid := storedArtifactPath(root, name)
	if !valid || root == "" {
		s.sendJSON(w, r, http.StatusNotFound, map[string]any{
			"ok": false, "error": "artifact not found: " + name,
		})
		return
	}
	displayName := filepath.Base(filepath.FromSlash(name))
	if err := s.serveFile(w, r, path, displayName); err != nil {
		s.handleError(w, r, err)
	}
}

func (s *Server) handleJobCreate(r *http.Request) (jobMeta, error) {
	raw, err := s.readBody(r)
	if err != nil {
		return jobMeta{}, err
	}
	req, err := parseCommandRequest(raw, s.cfg.JobTimeout, s.cfg.JobMaxTimeout)
	if err != nil {
		return jobMeta{}, err
	}
	cwd, err := s.resolveCwd(req.Cwd)
	if err != nil {
		return jobMeta{}, err
	}
	artifactSpecs, err := s.resolveArtifactSpecs(req.Artifacts, cwd)
	if err != nil {
		return jobMeta{}, err
	}
	timeout := time.Duration(req.Timeout * float64(time.Second))
	return s.jobs.create(req.Command, cwd, timeout, req.Env, artifactSpecs)
}

func (s *Server) handleJobLogs(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method == http.MethodGet && followRequested(r) {
		s.handleJobLogsFollow(w, r, id)
		return
	}
	meta, ok := s.jobs.get(id)
	if !ok {
		s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "job not found: " + id})
		return
	}
	f, err := os.Open(meta.OutputPath)
	if err != nil {
		if os.IsNotExist(err) {
			s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "log not found for job: " + id})
			return
		}
		s.sendJSON(w, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "cannot open job log"})
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		s.sendJSON(w, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "cannot stat job log"})
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", `inline; filename="`+id+`.log"`)
	http.ServeContent(w, r, id+".log", fi.ModTime(), f)
}
