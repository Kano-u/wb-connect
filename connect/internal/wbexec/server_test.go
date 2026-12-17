package wbexec

import (
	"bytes"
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
)

func newTestWbServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		Bind:           "127.0.0.1",
		Port:           0,
		Workdir:        dir,
		Shell:          "/bin/sh",
		DefaultTimeout: 10e9,
		MaxTimeout:     30e9,
		MaxOutput:      1024,
		MaxBody:        1024 * 1024,
		MaxUpload:      1024 * 1024,
		Token:          "",
	}
	if runtime.GOOS == "windows" {
		cfg.Shell = "sh"
	}
	if _, err := os.Stat(cfg.Shell); err != nil && runtime.GOOS != "windows" {
		t.Skipf("shell %s not available", cfg.Shell)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewServer(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func doJSON(t *testing.T, s *Server, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestParseExecRequest(t *testing.T) {
	cfg := Config{DefaultTimeout: 10e9, MaxTimeout: 30e9}
	if _, err := parseExecRequest([]byte(`{}`), cfg); err == nil {
		t.Fatal("empty cmd should fail")
	}
	req, err := parseExecRequest([]byte(`{"cmd":"echo hi","timeout":5,"env":{"A":"B"}}`), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if req.Command != "echo hi" || req.Env["A"] != "B" {
		t.Fatalf("unexpected request: %+v", req)
	}
}

func TestExecEndpointAndToken(t *testing.T) {
	s, _ := newTestWbServer(t)

	rec := doJSON(t, s, http.MethodPost, "/__exec", map[string]any{"cmd": "printf hello"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var res execResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(res.Stdout) != "hello" || res.ExitCode != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}

	s.cfg.Token = "secret"
	rec = doJSON(t, s, http.MethodPost, "/__exec", map[string]any{"cmd": "echo x"}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token code=%d want 401", rec.Code)
	}
	rec = doJSON(t, s, http.MethodPost, "/__exec", map[string]any{"cmd": "echo x"}, map[string]string{"X-Exec-Token": "secret"})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestUploadDownloadRoundTrip(t *testing.T) {
	s, dir := newTestWbServer(t)
	payload := []byte("binary\x00data-123")
	req := httptest.NewRequest(http.MethodPost, "/__upload?path=nested/file.bin", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(dir, "nested", "file.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("uploaded content mismatch: %q", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/__download?path=nested/file.bin", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("download code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("download content mismatch: %q", rec.Body.Bytes())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "file.bin") {
		t.Fatalf("Content-Disposition=%q", cd)
	}

	// Missing path -> 400.
	req = httptest.NewRequest(http.MethodGet, "/__download", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing path code=%d want 400", rec.Code)
	}
}

func TestHealthAndNotFound(t *testing.T) {
	s, _ := newTestWbServer(t)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), Service) {
		t.Fatalf("health code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("not found code=%d", rec.Code)
	}
}
