package wbexec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type artifactListResponse struct {
	OK        bool          `json:"ok"`
	ID        string        `json:"id"`
	Artifacts []jobArtifact `json:"artifacts"`
}

func getArtifacts(t *testing.T, s *Server, id string) artifactListResponse {
	t.Helper()
	rec := doJSON(t, s, http.MethodGet, "/__jobs/"+id+"/artifacts", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("artifacts list code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp artifactListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestJobArtifactsCollectionDownloadAndRange(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	created := createJob(t, s, map[string]any{
		"cmd": `mkdir -p out/sub && printf alpha > out/a.txt && printf beta > out/sub/b.txt && printf job-log`,
		"artifacts": []any{
			"out",
			map[string]any{"path": "out/a.txt", "name": "report.txt"},
		},
	})
	done := waitJobStatus(t, s, created.ID, jobStatusSucceeded)
	if len(done.ArtifactErrors) != 0 {
		t.Fatalf("unexpected artifact errors: %v", done.ArtifactErrors)
	}
	// "out" contains a.txt/sub/b.txt; the named file report.txt is an extra entry.
	want := map[string]string{
		"out/a.txt":     "alpha",
		"out/sub/b.txt": "beta",
		"report.txt":    "alpha",
	}
	if len(done.Artifacts) != len(want) {
		t.Fatalf("artifacts=%+v want %d entries", done.Artifacts, len(want))
	}
	byName := map[string]jobArtifact{}
	for _, art := range done.Artifacts {
		byName[art.Name] = art
		sum := sha256.Sum256([]byte(want[art.Name]))
		if art.Size != int64(len(want[art.Name])) || art.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("artifact metadata wrong for %s: %+v", art.Name, art)
		}
		if _, ok := want[art.Name]; !ok {
			t.Fatalf("unexpected artifact %s", art.Name)
		}
	}
	if len(byName) != len(want) {
		t.Fatalf("missing artifact entries: %+v", done.Artifacts)
	}
	listed := getArtifacts(t, s, created.ID)
	if len(listed.Artifacts) != len(want) || listed.ID != created.ID {
		t.Fatalf("artifact list mismatch: %+v", listed)
	}

	// Logs and artifacts stay separate.
	code, logBody := jobLogs(t, s, created.ID)
	if code != http.StatusOK || logBody != "job-log" {
		t.Fatalf("job log changed by artifacts: code=%d body=%q", code, logBody)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__jobs/"+created.ID+"/artifacts/out/sub/b.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "beta" {
		t.Fatalf("artifact download code=%d body=%q", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "b.txt") {
		t.Fatalf("artifact Content-Disposition=%q", cd)
	}
	req := httptest.NewRequest(http.MethodGet, "/__jobs/"+created.ID+"/artifacts/out/a.txt", nil)
	req.Header.Set("Range", "bytes=1-3")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "lph" {
		t.Fatalf("artifact range code=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__jobs/"+created.ID+"/artifacts/missing.txt", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing artifact code=%d want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__jobs/"+created.ID+"/artifacts/out/../meta.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("traversal artifact code=%d want 404", rec.Code)
	}
}

func TestJobArtifactsMissingAndFailedPacking(t *testing.T) {
	s, _ := newJobTestServer(t, nil)
	missing := createJob(t, s, map[string]any{
		"cmd":       "printf ok",
		"artifacts": []string{"does-not-exist.tar.gz"},
	})
	done := waitJobStatus(t, s, missing.ID, jobStatusSucceeded)
	if len(done.Artifacts) != 0 || len(done.ArtifactErrors) == 0 ||
		!strings.Contains(done.ArtifactErrors[0], "not found") {
		t.Fatalf("missing artifact should be reported: %+v", done)
	}

	failed := createJob(t, s, map[string]any{
		"cmd":       "printf 'pack failed' >&2; touch out.tmp; exit 3",
		"artifacts": []string{"out.tar.gz"},
	})
	done = waitJobStatus(t, s, failed.ID, jobStatusFailed)
	if done.ExitCode == nil || *done.ExitCode != 3 {
		t.Fatalf("failed job metadata wrong: %+v", done)
	}
	if len(done.Artifacts) != 0 {
		t.Fatalf("failed job must not collect partial artifacts: %+v", done)
	}
	if listed := getArtifacts(t, s, failed.ID); len(listed.Artifacts) != 0 {
		t.Fatalf("failed job artifacts should be empty: %+v", listed)
	}
}

func TestJobArtifactsValidationAndRetentionAndPersistence(t *testing.T) {
	cfg := newJobTestConfig(t)
	cfg.ArtifactRetention = 1
	s := newJobTestServerWithConfig(t, cfg)

	badCases := []struct {
		name        string
		artifacts   any
		wantStatus  int
		wantMessage string
	}{
		{"not array", "out", http.StatusBadRequest, "'artifacts' must be an array"},
		{"empty path", []any{""}, http.StatusBadRequest, "non-empty"},
		{"bad name separator", []any{map[string]any{"path": "x", "name": "a/b"}}, http.StatusBadRequest, "name"},
		{"bad object", []any{map[string]any{"path": "x", "extra": 1}}, http.StatusBadRequest, "artifacts[0]"},
		{"duplicate names", []any{
			map[string]any{"path": "a", "name": "same"},
			map[string]any{"path": "b", "name": "same"},
		}, http.StatusBadRequest, "duplicates"},
	}
	for _, tc := range badCases {
		rec := doJSON(t, s, http.MethodPost, "/__jobs", map[string]any{
			"cmd":       "true",
			"artifacts": tc.artifacts,
		}, nil)
		if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), tc.wantMessage) {
			t.Errorf("%s: code=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	rec := doJSON(t, s, http.MethodPost, "/__exec", map[string]any{
		"cmd":       "true",
		"artifacts": []string{"out"},
	}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("artifacts on /__exec code=%d want 400", rec.Code)
	}

	first := createJob(t, s, map[string]any{
		"cmd":       "printf one > one.txt",
		"artifacts": []string{"one.txt"},
	})
	waitJobStatus(t, s, first.ID, jobStatusSucceeded)
	if arts := getArtifacts(t, s, first.ID); len(arts.Artifacts) != 1 {
		t.Fatalf("first job artifacts missing: %+v", arts)
	}
	second := createJob(t, s, map[string]any{
		"cmd":       "printf two > two.txt",
		"artifacts": []string{"two.txt"},
	})
	waitJobStatus(t, s, second.ID, jobStatusSucceeded)
	if arts := getArtifacts(t, s, second.ID); len(arts.Artifacts) != 1 {
		t.Fatalf("second job artifacts missing: %+v", arts)
	}
	if arts := getArtifacts(t, s, first.ID); len(arts.Artifacts) != 0 {
		t.Fatalf("oldest job artifacts should be pruned by ArtifactRetention=1: %+v", arts)
	}
	// Pruned artifacts must not delete logs.
	if code, body := jobLogs(t, s, first.ID); code != http.StatusOK || body != "" {
		t.Fatalf("pruned artifact job log should remain readable: code=%d body=%q", code, body)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__jobs/"+first.ID+"/artifacts/one.txt", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("pruned artifact download code=%d want 404", rec.Code)
	}

	// Persistence across restart: artifacts metadata and download still work.
	s.Close()
	s2 := newJobTestServerWithConfig(t, cfg)
	_, detail := getJob(t, s2, second.ID)
	if len(detail.Artifacts) != 1 || detail.Artifacts[0].Name != "two.txt" {
		t.Fatalf("artifacts lost after restart: %+v", detail)
	}
	rec = httptest.NewRecorder()
	s2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__jobs/"+second.ID+"/artifacts/two.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "two" {
		t.Fatalf("artifact download after restart code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func newJobTestServerWithConfig(t *testing.T, cfg Config) *Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewServer(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// Keep artifact tests free of imports that differ between platforms.
func TestJobArtifactSpecParsing(t *testing.T) {
	specs, err := parseArtifactSpecs(json.RawMessage(`["a", {"path":"b","name":"c"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 2 || specs[0].Path != "a" || specs[1].Path != "b" || specs[1].Name != "c" {
		t.Fatalf("unexpected specs: %+v", specs)
	}
	dir := t.TempDir()
	spec, _ := newTestWbServer(t)
	resolved, err := spec.resolveArtifactSpecs(specs, dir)
	if err != nil {
		t.Fatal(err)
	}
	if resolved[0].Name != "a" || resolved[1].Name != "c" ||
		resolved[0].Path != filepath.Join(dir, "a") {
		t.Fatalf("unexpected resolved specs: %+v", resolved)
	}
	if _, err := os.Stat(filepath.Join(dir, "a")); !os.IsNotExist(err) {
		t.Fatal("resolving artifact specs must not create files")
	}
}
