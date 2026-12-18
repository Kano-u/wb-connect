package wbexec

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ApiError is a client-visible HTTP error.
type ApiError struct {
	Status  int
	Message string
}

func (e *ApiError) Error() string { return e.Message }

func apiErr(status int, format string, args ...any) *ApiError {
	return &ApiError{Status: status, Message: fmt.Sprintf(format, args...)}
}

// Server implements the wbexec HTTP API.
type Server struct {
	cfg   Config
	start time.Time
	log   *slog.Logger
	jobs  *jobManager
}

// NewServer validates the configuration and returns a ready handler.
func NewServer(cfg Config, logger *slog.Logger) (*Server, error) {
	if cfg.Shell == "" {
		return nil, errors.New("shell not configured")
	}
	if fi, err := os.Stat(cfg.Workdir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("workdir is not a directory: %s", cfg.Workdir)
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = time.Hour
	}
	if cfg.JobMaxTimeout < cfg.JobTimeout {
		cfg.JobMaxTimeout = cfg.JobTimeout
	}
	if cfg.MaxJobs <= 0 {
		cfg.MaxJobs = 4
	}
	if cfg.JobRetention <= 0 {
		cfg.JobRetention = 100
	}
	if cfg.JobsDir == "" {
		if stateDir := strings.TrimSpace(os.Getenv("WB_STATE_DIR")); stateDir != "" {
			cfg.JobsDir = filepath.Join(stateDir, "jobs")
		} else {
			cfg.JobsDir = filepath.Join(cfg.Workdir, ".wbexec-jobs")
		}
	}
	absJobsDir, err := filepath.Abs(cfg.JobsDir)
	if err != nil {
		return nil, fmt.Errorf("invalid jobs directory: %w", err)
	}
	cfg.JobsDir = absJobsDir
	if logger == nil {
		logger = slog.Default()
	}
	jobs, err := newJobManager(cfg, logger)
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, start: time.Now(), log: logger, jobs: jobs}, nil
}

// Close stops queued jobs and terminates running job process groups.
func (s *Server) Close() {
	if s.jobs != nil {
		s.jobs.close()
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

// Unwrap and Flush keep streaming APIs (http.ResponseController, Flusher)
// working through the logging wrapper.
func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sw := &statusWriter{ResponseWriter: w}
	started := time.Now()
	defer func() {
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		s.log.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"bytes", sw.bytes,
			"duration_ms", time.Since(started).Milliseconds(),
			"remote", r.RemoteAddr,
		)
	}()
	s.route(sw, r)
}

func cleanPath(p string) string {
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "/"
	}
	return p
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	path := cleanPath(r.URL.Path)
	if isJobsPath(path) {
		s.routeJobs(w, r, path)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		switch path {
		case "/":
			s.sendJSON(w, r, http.StatusOK, map[string]any{
				"ok":       true,
				"service":  Service,
				"version":  Version,
				"message":  `POST /__exec with JSON {"cmd": "..."} to run a command.`,
				"exec":     "/__exec",
				"upload":   "/__upload?path=<remote>",
				"download": "/__download?path=<remote>",
				"jobs":     "/__jobs",
				"health":   "/healthz",
			})
		case "/healthz":
			s.sendJSON(w, r, http.StatusOK, map[string]any{
				"ok":                true,
				"service":           Service,
				"version":           Version,
				"uptime_s":          int(time.Since(s.start).Seconds()),
				"default_cwd":       s.cfg.Workdir,
				"max_timeout_s":     s.cfg.MaxTimeout.Seconds(),
				"max_output_bytes":  s.cfg.MaxOutput,
				"max_upload_bytes":  s.cfg.MaxUpload,
				"max_jobs":          s.cfg.MaxJobs,
				"job_retention":     s.cfg.JobRetention,
				"job_max_timeout_s": s.cfg.JobMaxTimeout.Seconds(),
			})
		case "/__download", "/download":
			if err := s.checkToken(r); err != nil {
				s.handleError(w, r, err)
				return
			}
			if err := s.handleDownload(w, r); err != nil {
				s.handleError(w, r, err)
			}
		default:
			s.sendJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"})
		}
	case http.MethodPost:
		switch path {
		case "/__exec", "/exec":
			result, err := s.handleExec(r)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			s.sendJSON(w, r, http.StatusOK, result)
		case "/__upload", "/upload":
			result, err := s.handleUpload(r)
			if err != nil {
				s.handleError(w, r, err)
				return
			}
			s.sendJSON(w, r, http.StatusOK, result)
		default:
			s.sendJSON(w, r, http.StatusNotFound, map[string]any{
				"ok":    false,
				"error": "not found; POST /__exec or /__upload",
			})
		}
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		s.sendJSON(w, r, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
	}
}

func (s *Server) handleError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *ApiError
	if errors.As(err, &ae) {
		s.sendJSON(w, r, ae.Status, map[string]any{"ok": false, "error": ae.Message})
		return
	}
	s.log.Error("unexpected error", "path", r.URL.Path, "err", err)
	s.sendJSON(w, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal server error"})
}

func (s *Server) sendJSON(w http.ResponseWriter, r *http.Request, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		s.log.Error("json marshal failed", "err", err)
		status = http.StatusInternalServerError
		body = []byte(`{"ok":false,"error":"internal server error"}`)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) checkToken(r *http.Request) error {
	if s.cfg.Token == "" {
		return nil
	}
	provided := r.Header.Get("X-Exec-Token")
	if subtle.ConstantTimeCompare([]byte(provided), []byte(s.cfg.Token)) != 1 {
		return apiErr(http.StatusUnauthorized, "missing or invalid X-Exec-Token")
	}
	return nil
}

func expandHome(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func (s *Server) resolveCwd(requested string) (string, error) {
	if requested == "" {
		return s.cfg.Workdir, nil
	}
	path := expandHome(requested)
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.cfg.Workdir, path)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", apiErr(http.StatusBadRequest, "'cwd' is invalid: %v", err)
	}
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		return "", apiErr(http.StatusBadRequest, "'cwd' does not exist or is not a directory: %s", path)
	}
	return path, nil
}

func (s *Server) resolvePath(requested string) (string, error) {
	if requested == "" {
		return "", apiErr(http.StatusBadRequest, "'path' must be a non-empty string")
	}
	if strings.ContainsRune(requested, 0) {
		return "", apiErr(http.StatusBadRequest, "'path' must not contain NUL bytes")
	}
	path := expandHome(requested)
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.cfg.Workdir, path)
	}
	return filepath.Abs(path)
}

func (s *Server) queryPath(r *http.Request) (string, error) {
	values, ok := r.URL.Query()["path"]
	if !ok || len(values) == 0 || strings.TrimSpace(values[0]) == "" {
		return "", apiErr(http.StatusBadRequest, "'path' query parameter is required")
	}
	return s.resolvePath(values[0])
}

func asciiFallback(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 32 && r < 127 && r != '"' && r != '\\' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func rfc5987Escape(name string) string {
	// Equivalent to Python's urllib.parse.quote(name, safe="").
	return strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) error {
	path, err := s.queryPath(r)
	if err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return apiErr(http.StatusNotFound, "file not found: %s", path)
		}
		return apiErr(http.StatusBadRequest, "cannot stat file: %v", err)
	}
	if !fi.Mode().IsRegular() {
		return apiErr(http.StatusBadRequest, "not a regular file: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return apiErr(http.StatusBadRequest, "cannot open file: %v", err)
	}
	defer f.Close()

	name := filepath.Base(path)
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	h.Set("Content-Disposition", "attachment; filename=\""+asciiFallback(name)+"\"; filename*=UTF-8''"+rfc5987Escape(name))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return nil
	}
	buf := make([]byte, 64*1024)
	_, copyErr := io.CopyBuffer(w, f, buf)
	if copyErr != nil && !errors.Is(copyErr, io.ErrClosedPipe) {
		s.log.Debug("download write interrupted", "path", path, "err", copyErr)
	}
	return nil
}

func (s *Server) requireContentLength(r *http.Request, allowZero bool) (int64, error) {
	if r.ContentLength < 0 {
		return 0, apiErr(http.StatusLengthRequired, "Content-Length required")
	}
	length := r.ContentLength
	if !allowZero && length == 0 {
		return 0, apiErr(http.StatusBadRequest, "request body is empty")
	}
	return length, nil
}

func (s *Server) handleUpload(r *http.Request) (any, error) {
	if err := s.checkToken(r); err != nil {
		return nil, err
	}
	path, err := s.queryPath(r)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		return nil, apiErr(http.StatusBadRequest, "destination is a directory: %s", path)
	}
	length, err := s.requireContentLength(r, true)
	if err != nil {
		return nil, err
	}
	if length > s.cfg.MaxUpload {
		return nil, apiErr(http.StatusRequestEntityTooLarge, "upload too large (max %d bytes)", s.cfg.MaxUpload)
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, apiErr(http.StatusBadRequest, "cannot create parent directory: %v", err)
	}
	started := time.Now()
	tmp, err := os.CreateTemp(parent, ".wbupload.*")
	if err != nil {
		return nil, apiErr(http.StatusBadRequest, "cannot create temporary upload file: %v", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	written, copyErr := io.CopyN(tmp, r.Body, length)
	closeErr := tmp.Close()
	if copyErr != nil || written != length {
		return nil, apiErr(http.StatusBadRequest, "request body truncated (%d bytes missing)", length-written)
	}
	if closeErr != nil {
		return nil, apiErr(http.StatusInternalServerError, "cannot finish upload: %v", closeErr)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return nil, apiErr(http.StatusBadRequest, "cannot move upload into place: %v", err)
	}
	tmpPath = ""
	return map[string]any{
		"ok":          true,
		"path":        path,
		"size":        length,
		"duration_ms": time.Since(started).Milliseconds(),
	}, nil
}

type execRequest struct {
	Command string
	Cwd     string
	Timeout float64
	Env     map[string]string
}

func parseExecRequest(raw []byte, cfg Config) (execRequest, error) {
	return parseCommandRequest(raw, cfg.DefaultTimeout, cfg.MaxTimeout)
}

func parseCommandRequest(raw []byte, defaultTimeout, maxTimeout time.Duration) (execRequest, error) {
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&top); err != nil {
		return execRequest{}, apiErr(http.StatusBadRequest, "invalid JSON: %v", err)
	}
	if top == nil {
		return execRequest{}, apiErr(http.StatusBadRequest, "JSON body must be an object")
	}
	req := execRequest{Timeout: defaultTimeout.Seconds()}

	if v, ok := top["cmd"]; !ok {
		return req, apiErr(http.StatusBadRequest, "'cmd' must be a non-empty string")
	} else {
		var cmd string
		if err := json.Unmarshal(v, &cmd); err != nil || strings.TrimSpace(cmd) == "" {
			return req, apiErr(http.StatusBadRequest, "'cmd' must be a non-empty string")
		}
		req.Command = cmd
	}

	if v, ok := top["cwd"]; ok && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		var cwd string
		if err := json.Unmarshal(v, &cwd); err != nil {
			return req, apiErr(http.StatusBadRequest, "'cwd' must be a string")
		}
		req.Cwd = cwd
	}

	if v, ok := top["timeout"]; ok {
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return req, apiErr(http.StatusBadRequest, "'timeout' must be a positive number of seconds")
		}
		var timeout float64
		if err := json.Unmarshal(v, &timeout); err != nil || timeout <= 0 {
			return req, apiErr(http.StatusBadRequest, "'timeout' must be a positive number of seconds")
		}
		if timeout > maxTimeout.Seconds() {
			return req, apiErr(http.StatusBadRequest, "'timeout' exceeds max %g seconds", maxTimeout.Seconds())
		}
		req.Timeout = timeout
	}

	if v, ok := top["env"]; ok && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		var envMap map[string]json.RawMessage
		if err := json.Unmarshal(v, &envMap); err != nil {
			return req, apiErr(http.StatusBadRequest, "'env' must be an object of string values")
		}
		if len(envMap) > 100 {
			return req, apiErr(http.StatusBadRequest, "'env' has too many entries")
		}
		clean := make(map[string]string, len(envMap))
		for key, valRaw := range envMap {
			var val string
			if key == "" || strings.Contains(key, "=") || strings.ContainsRune(key, 0) ||
				json.Unmarshal(valRaw, &val) != nil || strings.ContainsRune(val, 0) {
				return req, apiErr(http.StatusBadRequest,
					"'env' keys must be non-empty strings and values must be strings (no NUL bytes)")
			}
			clean[key] = val
		}
		req.Env = clean
	}
	return req, nil
}

func (s *Server) readBody(r *http.Request) ([]byte, error) {
	length, err := s.requireContentLength(r, false)
	if err != nil {
		return nil, err
	}
	if length > s.cfg.MaxBody {
		return nil, apiErr(http.StatusRequestEntityTooLarge, "request body too large (max %d bytes)", s.cfg.MaxBody)
	}
	raw := make([]byte, length)
	if _, err := io.ReadFull(r.Body, raw); err != nil {
		return nil, apiErr(http.StatusBadRequest, "request body truncated: %v", err)
	}
	return raw, nil
}

func (s *Server) handleExec(r *http.Request) (any, error) {
	if err := s.checkToken(r); err != nil {
		return nil, err
	}
	raw, err := s.readBody(r)
	if err != nil {
		return nil, err
	}
	req, err := parseExecRequest(raw, s.cfg)
	if err != nil {
		return nil, err
	}
	cwd, err := s.resolveCwd(req.Cwd)
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(req.Timeout * float64(time.Second))
	return s.runCommand(req.Command, cwd, timeout, req.Env)
}
