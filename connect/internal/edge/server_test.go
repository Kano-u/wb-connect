package edge

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeHooks(t *testing.T, dir string, tokenFile, jsonFile string) string {
	t.Helper()
	path := filepath.Join(dir, "hooks.json")
	content := `{
  "hooks": {
    "/_internal/login": {
      "type": "cookie-login",
      "token_file": "` + filepath.ToSlash(tokenFile) + `",
      "cookie_prefix": "dsh-auth-",
      "cookie_host": "demo.app.workbuddy.host",
      "login_path": "/app/",
      "token_param": "token"
    },
    "/_internal/key": {
      "type": "json-header",
      "source_file": "` + filepath.ToSlash(jsonFile) + `",
      "json_field": "api_key",
      "override_env": "TEST_API_KEY",
      "header": "X-Test-Key",
      "value_prefix": "Bearer "
    }
  }
}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newTestServer(t *testing.T) (*Server, Config, string) {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "web.token")
	if err := os.WriteFile(tokenFile, []byte("  tok-123 \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	jsonFile := filepath.Join(dir, "config.json")
	if err := os.WriteFile(jsonFile, []byte(`{"api_key":"sk-test-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hooksFile := writeHooks(t, dir, tokenFile, jsonFile)
	t.Setenv("EDGE_HOOKS_FILE", hooksFile)
	t.Setenv("EDGE_PUBLIC_HOST", "demo.app.workbuddy.host")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewServer(cfg, logger), cfg, jsonFile
}

func TestHostOnly(t *testing.T) {
	cases := map[string]string{
		"Demo.App.WorkBuddy.Host:443": "demo.app.workbuddy.host",
		"[::1]:3000":                  "::1",
		"10.26.26.4":                  "10.26.26.4",
		" already.host ":              "already.host",
	}
	for in, want := range cases {
		if got := hostOnly(in); got != want {
			t.Errorf("hostOnly(%q)=%q want %q", in, got, want)
		}
	}
}

func TestCookieLoginFlow(t *testing.T) {
	s, cfg, _ := newTestServer(t)
	hook := cfg.Hooks["/_internal/login"]

	req := httptest.NewRequest(http.MethodGet, "/_internal/login", nil)
	req.Header.Set("X-Original-URI", "/app/?foo=1&sharecode=abc")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d want 401 body=%s", rec.Code, rec.Body.String())
	}
	wantLoc := "/app/?foo=1&sharecode=abc&token=tok-123"
	if got := rec.Header().Get("X-Login-Location"); got != wantLoc {
		t.Fatalf("X-Login-Location=%q want %q", got, wantLoc)
	}

	req = httptest.NewRequest(http.MethodGet, "/_internal/login", nil)
	req.Header.Set("Cookie", "other=1; "+hook.CookieName+"=1")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("cookie code=%d want 204", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/_internal/login", nil)
	req.Header.Set("X-Original-URI", "/app/?token=whatever")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("token param code=%d want 204", rec.Code)
	}
}

func TestCookieLoginMissingTokenFile(t *testing.T) {
	s, _, _ := newTestServer(t)
	for path, hook := range s.cfg.Hooks {
		if hook.Type == "cookie-login" {
			hook.TokenFile = filepath.Join(t.TempDir(), "missing")
			s.cfg.Hooks[path] = hook
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/_internal/login", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d want 503 body=%s", rec.Code, rec.Body.String())
	}
}

func TestJSONHeaderReadsAndRotates(t *testing.T) {
	s, _, jsonFile := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/_internal/key", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("code=%d want 204", rec.Code)
	}
	if got := rec.Header().Get("X-Test-Key"); got != "Bearer sk-test-1" {
		t.Fatalf("key=%q want Bearer sk-test-1", got)
	}

	if err := os.WriteFile(jsonFile, []byte(`{"api_key":"sk-test-2-new"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/_internal/key", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Test-Key"); got != "Bearer sk-test-2-new" {
		t.Fatalf("rotated key=%q want Bearer sk-test-2-new", got)
	}

	t.Setenv("TEST_API_KEY", "override-key")
	req = httptest.NewRequest(http.MethodGet, "/_internal/key", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Test-Key"); got != "Bearer override-key" {
		t.Fatalf("override key=%q want Bearer override-key", got)
	}
}

func TestEdgeHealthAndNotFound(t *testing.T) {
	s, _, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), Service) {
		t.Fatalf("health code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_internal/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("not found code=%d", rec.Code)
	}
}
