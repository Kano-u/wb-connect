package wbexec

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackArchiveAndErrors(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar not available")
	}
	s, dir := newTestWbServer(t)
	src := filepath.Join(dir, "src", "pkg")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := doJSON(t, s, http.MethodPost, "/__pack", map[string]any{
		"path":   "src/pkg",
		"output": "dist/pkg.tar.gz",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("pack code=%d body=%s", rec.Code, rec.Body.String())
	}
	var result struct {
		OK     bool   `json:"ok"`
		Path   string `json:"path"`
		Format string `json:"format"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "dist", "pkg.tar.gz")
	if !result.OK || result.Path != archive || result.Format != "tar.gz" || result.Size <= 0 {
		t.Fatalf("unexpected pack result: %+v", result)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if result.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("pack sha256=%s want %s", result.SHA256, hex.EncodeToString(sum[:]))
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			files[hdr.Name] = string(data)
		}
	}
	if files["pkg/a.txt"] != "alpha" || files["pkg/sub/b.txt"] != "beta" {
		t.Fatalf("unexpected archive contents: %v", files)
	}

	// Default output lives under the packs dir and .tar infers format.
	rec = doJSON(t, s, http.MethodPost, "/__pack", map[string]any{"path": "src/pkg", "output": "dist/plain.tar"}, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"format":"tar"`) {
		t.Fatalf("plain tar pack code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, s, http.MethodPost, "/__pack", map[string]any{"path": "src/pkg"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("default-output pack code=%d body=%s", rec.Code, rec.Body.String())
	}
	var defaultResult struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &defaultResult); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(defaultResult.Path, s.cfg.PacksDir) {
		t.Fatalf("default pack output %q not under packs dir %q", defaultResult.Path, s.cfg.PacksDir)
	}
	if _, err := os.Stat(defaultResult.Path); err != nil {
		t.Fatalf("default pack output missing: %v", err)
	}
	if _, err := exec.LookPath("zstd"); err == nil {
		rec = doJSON(t, s, http.MethodPost, "/__pack", map[string]any{
			"path":   "src/pkg",
			"format": "tar.zst",
			"output": "dist/pkg.tar.zst",
		}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("zstd pack code=%d body=%s", rec.Code, rec.Body.String())
		}
		stored, err := os.ReadFile(filepath.Join(dir, "dist", "pkg.tar.zst"))
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) < 4 || stored[0] != 0x28 || stored[1] != 0xb5 || stored[2] != 0x2f || stored[3] != 0xfd {
			t.Fatalf("zstd output has wrong magic: %x", stored[:min(4, len(stored))])
		}
	} else {
		t.Log("zstd not available; skipping tar.zst pack check")
	}

	cases := []struct {
		name string
		body map[string]any
		code int
	}{
		{"missing path", map[string]any{}, http.StatusBadRequest},
		{"not found", map[string]any{"path": "src/missing"}, http.StatusNotFound},
		{"bad format", map[string]any{"path": "src/pkg", "format": "zip"}, http.StatusBadRequest},
		{"output inside source", map[string]any{"path": "src/pkg", "output": "src/pkg/inside.tar.gz"}, http.StatusBadRequest},
		{"output equals source", map[string]any{"path": "src/pkg", "output": "src/pkg"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		rec := doJSON(t, s, http.MethodPost, "/__pack", tc.body, nil)
		if rec.Code != tc.code {
			t.Errorf("%s: code=%d want %d body=%s", tc.name, rec.Code, tc.code, rec.Body.String())
		}
	}
	// A failed pack must not leave temp files in the destination directory.
	entries, _ := os.ReadDir(filepath.Join(dir, "src", "pkg"))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".wbpack") {
			t.Fatalf("temporary pack file left behind: %s", entry.Name())
		}
	}
}

func TestCompressedCommandProtocolAndCapabilities(t *testing.T) {
	s, _ := newTestWbServer(t)

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"protocol_version":2`) ||
		!strings.Contains(rec.Body.String(), `cmd_gzip_base64`) {
		t.Fatalf("healthz missing capabilities: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__capabilities", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"download_range"`) ||
		!strings.Contains(rec.Body.String(), `snapshot_export`) {
		t.Fatalf("capabilities code=%d body=%s", rec.Code, rec.Body.String())
	}

	command := `printf '你好，世界-%s' ok`
	encoded := encodeTestCommand(t, command)
	rec = doJSON(t, s, http.MethodPost, "/__exec", map[string]any{"cmd_gzip_base64": encoded}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("compressed exec code=%d body=%s", rec.Code, rec.Body.String())
	}
	var res execResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "你好，世界-ok" || res.ExitCode != 0 {
		t.Fatalf("compressed exec result: %+v", res)
	}

	// Legacy cmd still works, and a raw cmd is ignored when compressed is present.
	rec = doJSON(t, s, http.MethodPost, "/__exec", map[string]any{"cmd": "printf legacy"}, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "legacy") {
		t.Fatalf("legacy exec code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, s, http.MethodPost, "/__exec", map[string]any{
		"cmd":             "printf wrong",
		"cmd_gzip_base64": encodeTestCommand(t, "printf compressed-wins"),
	}, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "compressed-wins") ||
		strings.Contains(rec.Body.String(), "wrong") {
		t.Fatalf("compressed precedence failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Jobs use the same decoder.
	rec = doJSON(t, s, http.MethodPost, "/__jobs", map[string]any{
		"cmd_gzip_base64": encodeTestCommand(t, "printf job-compressed"),
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("compressed job create code=%d body=%s", rec.Code, rec.Body.String())
	}

	gzipBytes := func(s string) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write([]byte(s))
		_ = zw.Close()
		return buf.Bytes()
	}
	badCases := []struct {
		name  string
		value any
	}{
		{"invalid base64", "%%%%"},
		{"not gzip", base64.StdEncoding.EncodeToString([]byte("plain text"))},
		{"empty decoded", base64.StdEncoding.EncodeToString(gzipBytes("   \n"))},
		{"invalid utf8", base64.StdEncoding.EncodeToString(gzipBytes("\xff\xfe"))},
		{"too large", base64.StdEncoding.EncodeToString(gzipBytes(strings.Repeat("a", maxDecodedCommandBytes+10)))},
		{"not string", 123},
	}
	for _, tc := range badCases {
		rec := doJSON(t, s, http.MethodPost, "/__exec", map[string]any{"cmd_gzip_base64": tc.value}, nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d want 400 body=%s", tc.name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "cmd_gzip_base64") {
			t.Errorf("%s: error should mention cmd_gzip_base64: %s", tc.name, rec.Body.String())
		}
	}
	rec = doJSON(t, s, http.MethodPost, "/__exec", map[string]any{}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing both cmd fields code=%d", rec.Code)
	}
}

func encodeTestCommand(t *testing.T, command string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(command)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}
