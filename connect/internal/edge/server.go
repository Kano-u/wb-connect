package edge

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server answers nginx internal auth_request calls. It never proxies
// application traffic.
type Server struct {
	cfg   Config
	start time.Time
	log   *slog.Logger

	cacheMu sync.Mutex
	cache   map[string]cachedText
}

type cachedText struct {
	mtimeNS int64
	size    int64
	text    string
}

// NewServer returns an auth_request helper handler.
func NewServer(cfg Config, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		cfg:   cfg,
		start: time.Now(),
		log:   logger,
		cache: make(map[string]cachedText),
	}
}

func (s *Server) readCachedText(path string) string {
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	key := cachedText{mtimeNS: fi.ModTime().UnixNano(), size: fi.Size()}
	s.cacheMu.Lock()
	if cached, ok := s.cache[path]; ok && cached.mtimeNS == key.mtimeNS && cached.size == key.size {
		s.cacheMu.Unlock()
		return cached.text
	}
	s.cacheMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(data))
	s.cacheMu.Lock()
	s.cache[path] = cachedText{mtimeNS: key.mtimeNS, size: key.size, text: text}
	s.cacheMu.Unlock()
	return text
}

func (s *Server) jsonHeaderValue(hook Hook) string {
	if hook.OverrideEnv != "" {
		if v := strings.TrimSpace(os.Getenv(hook.OverrideEnv)); v != "" {
			return hook.ValuePrefix + v
		}
	}
	text := s.readCachedText(hook.SourceFile)
	if text == "" {
		return ""
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(text), &data); err != nil {
		s.log.Warn("invalid JSON hook source", "path", hook.SourceFile, "err", err)
		return ""
	}
	key, ok := data[hook.JSONField].(string)
	if !ok {
		return ""
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	return hook.ValuePrefix + key
}

func hasCookie(cookieHeader, name string) bool {
	for _, part := range strings.Split(cookieHeader, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, value, ok := strings.Cut(part, "=")
		if ok && strings.TrimSpace(key) == name && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

type queryPair struct {
	key   string
	value string
}

func parseQueryOrdered(raw string) []queryPair {
	var pairs []queryPair
	for _, field := range strings.Split(raw, "&") {
		if field == "" {
			continue
		}
		keyRaw, valueRaw, _ := strings.Cut(field, "=")
		key, err := url.QueryUnescape(keyRaw)
		if err != nil {
			continue
		}
		value, err := url.QueryUnescape(valueRaw)
		if err != nil {
			continue
		}
		pairs = append(pairs, queryPair{key: key, value: value})
	}
	return pairs
}

func (s *Server) handleCookieLogin(hook Hook, w http.ResponseWriter, r *http.Request) {
	originalURI := r.Header.Get("X-Original-URI")
	if originalURI == "" {
		originalURI = hook.LoginPath
	}
	_, rawQuery, _ := strings.Cut(originalURI, "?")
	if i := strings.IndexByte(rawQuery, '#'); i >= 0 {
		rawQuery = rawQuery[:i]
	}
	pairs := parseQueryOrdered(rawQuery)

	hasTokenParam := false
	for _, p := range pairs {
		if p.key == hook.TokenParam && strings.TrimSpace(p.value) != "" {
			hasTokenParam = true
			break
		}
	}
	token := s.readCachedText(hook.TokenFile)
	loginLocation := ""
	if token != "" {
		var b strings.Builder
		b.WriteString(hook.LoginPath)
		b.WriteByte('?')
		first := true
		for _, p := range pairs {
			if p.key == hook.TokenParam {
				continue
			}
			if !first {
				b.WriteByte('&')
			}
			first = false
			b.WriteString(url.QueryEscape(p.key))
			b.WriteByte('=')
			b.WriteString(url.QueryEscape(p.value))
		}
		if !first {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(hook.TokenParam))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(token))
		loginLocation = b.String()
	}
	if hasCookie(r.Header.Get("Cookie"), hook.CookieName) || hasTokenParam {
		var headers map[string]string
		if loginLocation != "" {
			headers = map[string]string{hook.LoginHeader: loginLocation}
		}
		writeResponse(w, r, http.StatusNoContent, nil, headers)
		return
	}
	if token == "" {
		writeJSON(w, r, hook.MissingStatus, map[string]any{
			"ok":    false,
			"error": "auth token file is not ready: " + hook.TokenFile,
		}, nil)
		return
	}
	writeResponse(w, r, hook.RedirectStatus, nil, map[string]string{
		hook.LoginHeader: loginLocation,
	})
}

func isLatin1(s string) bool {
	for _, r := range s {
		if r > 0xff {
			return false
		}
	}
	return true
}

func (s *Server) handleJSONHeader(hook Hook, w http.ResponseWriter, r *http.Request) {
	headers := map[string]string{}
	value := s.jsonHeaderValue(hook)
	if value != "" && isLatin1(value) {
		headers[hook.Header] = value
	} else if value != "" {
		s.log.Warn("hook value contains non-latin-1 characters; not injected", "hook", hook.Header)
	}
	writeResponse(w, r, http.StatusNoContent, nil, headers)
}

func writeResponse(w http.ResponseWriter, r *http.Request, status int, body []byte, headers map[string]string) {
	h := w.Header()
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	for k, v := range headers {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	if len(body) > 0 && r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, value any, headers map[string]string) {
	body, err := json.Marshal(value)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"ok":false,"error":"internal server error"}`)
	}
	h := headers
	if h == nil {
		h = map[string]string{}
	}
	h["Content-Type"] = "application/json; charset=utf-8"
	writeResponse(w, r, status, body, h)
}

type statusWriter struct {
	http.ResponseWriter
	status int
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
	return w.ResponseWriter.Write(p)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sw := &statusWriter{ResponseWriter: w}
	s.route(sw, r)
	status := sw.status
	if status == 0 {
		status = http.StatusOK
	}
	s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", status, "remote", r.RemoteAddr)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, r, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"}, nil)
		return
	}
	path := strings.TrimRight(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}
	if path == "/healthz" {
		paths := make([]string, 0, len(s.cfg.Hooks))
		for hookPath := range s.cfg.Hooks {
			paths = append(paths, hookPath)
		}
		sort.Strings(paths)
		writeJSON(w, r, http.StatusOK, map[string]any{
			"ok":        true,
			"service":   Service,
			"version":   Version,
			"uptime_s":  int(time.Since(s.start).Seconds()),
			"hooks":     paths,
			"hooksFile": s.cfg.HooksFile,
		}, nil)
		return
	}
	hook, ok := s.cfg.Hooks[path]
	if !ok {
		writeJSON(w, r, http.StatusNotFound, map[string]any{"ok": false, "error": "not found"}, nil)
		return
	}
	switch hook.Type {
	case "cookie-login":
		s.handleCookieLogin(hook, w, r)
	case "json-header":
		s.handleJSONHeader(hook, w, r)
	default:
		writeJSON(w, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "unknown hook type"}, nil)
	}
}
