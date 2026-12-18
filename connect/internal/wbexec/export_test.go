package wbexec

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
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

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readExportTar(t *testing.T, archivePath, format string) map[string][]byte {
	t.Helper()
	raw, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	var r io.Reader = bytes.NewReader(raw)
	switch format {
	case "tar":
	case "tar.gz":
		gz, err := gzip.NewReader(r)
		if err != nil {
			t.Fatal(err)
		}
		defer gz.Close()
		r = gz
	case "tar.zst":
		cmd := exec.Command("zstd", "-dc", archivePath)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("zstd -dc failed: %v", err)
		}
		r = bytes.NewReader(out)
	default:
		t.Fatalf("unsupported test format %s", format)
	}
	tr := tar.NewReader(r)
	files := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch hdr.Typeflag {
		case tar.TypeReg:
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			files[hdr.Name] = data
		case tar.TypeDir, tar.TypeSymlink:
			if _, ok := files[hdr.Name]; !ok {
				files[hdr.Name] = nil
			}
		}
	}
	return files
}

func assertNoExportTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".wbexport-") {
			t.Fatalf("temporary export file left behind: %s", entry.Name())
		}
	}
}

func TestExportArchiveManifestAndChecksums(t *testing.T) {
	s, dir := newTestWbServer(t)
	pkg := filepath.Join(dir, "src", "pkg")
	if err := os.MkdirAll(filepath.Join(pkg, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pkg, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "sub", "b.txt"), []byte(strings.Repeat("beta-", 30000)), 0o644); err != nil {
		t.Fatal(err)
	}
	etc := filepath.Join(dir, "src", "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(etc, "app.conf"), []byte("key=value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(dir, "src", "note.txt")
	if err := os.WriteFile(note, []byte("single file"), 0o644); err != nil {
		t.Fatal(err)
	}
	hasSymlink := os.Symlink("a.txt", filepath.Join(pkg, "link.txt")) == nil

	rec := doJSON(t, s, http.MethodPost, "/__export", map[string]any{
		"paths":  []string{"src/pkg", "src/etc"},
		"format": "tar.gz",
		"output": "dist/out.tar.gz",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("export code=%d body=%s", rec.Code, rec.Body.String())
	}
	var result struct {
		OK             bool     `json:"ok"`
		Path           string   `json:"path"`
		Sources        []string `json:"sources"`
		Format         string   `json:"format"`
		Size           int64    `json:"size"`
		SHA256         string   `json:"sha256"`
		ManifestPath   string   `json:"manifest_path"`
		ChecksumsPath  string   `json:"checksums_path"`
		Files          int      `json:"files"`
		Directories    int      `json:"directories"`
		Symlinks       int      `json:"symlinks"`
		Bytes          int64    `json:"bytes"`
		DurationMillis int64    `json:"duration_ms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "dist", "out.tar.gz")
	if !result.OK || result.Path != archive || result.Format != "tar.gz" || result.Size <= 0 {
		t.Fatalf("unexpected export result: %+v", result)
	}
	if len(result.Sources) != 2 || result.Sources[0] != pkg || result.Sources[1] != etc {
		t.Fatalf("unexpected sources: %v", result.Sources)
	}
	archiveBytes, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if result.SHA256 != sha256Hex(archiveBytes) || result.Size != int64(len(archiveBytes)) {
		t.Fatalf("archive checksum/size mismatch: %+v", result)
	}
	wantSymlinks := 0
	if hasSymlink {
		wantSymlinks = 1
	}
	if result.Files != 3 || result.Symlinks != wantSymlinks || result.Directories < 4 ||
		result.ManifestPath != archive+".manifest.json" ||
		result.ChecksumsPath != archive+".sha256" {
		t.Fatalf("unexpected export summary: %+v", result)
	}
	if result.Bytes <= int64(120000) {
		t.Fatalf("unexpected exported byte count: %d", result.Bytes)
	}
	assertNoExportTemps(t, filepath.Dir(archive))

	// Sidecar checksum must verify the archive itself.
	checksumsRaw, err := os.ReadFile(result.ChecksumsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(checksumsRaw) != result.SHA256+"  out.tar.gz\n" {
		t.Fatalf("unexpected checksum sidecar: %q", string(checksumsRaw))
	}

	// Sidecar manifest carries the archive hash and per-file hashes.
	var sidecar exportManifest
	sidecarRaw, err := os.ReadFile(result.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(sidecarRaw, &sidecar); err != nil {
		t.Fatal(err)
	}
	if sidecar.Archive == nil || sidecar.Archive.SHA256 != result.SHA256 || sidecar.Archive.Size != result.Size ||
		sidecar.Archive.Name != "out.tar.gz" {
		t.Fatalf("sidecar archive info wrong: %+v", sidecar.Archive)
	}
	if sidecar.Schema != exportManifestSchema || len(sidecar.Sources) != 2 || sidecar.Summary.Files != 3 {
		t.Fatalf("sidecar manifest wrong: %+v", sidecar)
	}

	files := readExportTar(t, archive, "tar.gz")
	if string(files["pkg/a.txt"]) != "alpha" || string(files["etc/app.conf"]) != "key=value\n" {
		t.Fatalf("archive contents wrong: %v", keysOf(files))
	}
	if hasSymlink {
		linkEntry := findEntry(sidecar.Entries, "pkg/link.txt")
		if linkEntry == nil || linkEntry.Type != "symlink" || linkEntry.LinkTarget != "a.txt" {
			t.Fatalf("symlink manifest entry wrong: %+v", linkEntry)
		}
	}
	var embedded exportManifest
	if err := json.Unmarshal(files[".wb-export/manifest.json"], &embedded); err != nil {
		t.Fatalf("embedded manifest missing/invalid: %v", err)
	}
	if embedded.Archive != nil {
		t.Fatalf("embedded manifest must not include archive self-hash: %+v", embedded.Archive)
	}
	if embedded.Schema != exportManifestSchema || embedded.Format != "tar.gz" {
		t.Fatalf("embedded manifest wrong: %+v", embedded)
	}
	checksums, ok := files[".wb-export/SHA256SUMS"]
	if !ok {
		t.Fatal("embedded SHA256SUMS missing")
	}
	for _, entry := range embedded.Entries {
		if entry.Type != "file" {
			continue
		}
		data, ok := files[entry.Path]
		if !ok {
			t.Fatalf("manifest file missing from archive: %s", entry.Path)
		}
		if entry.SHA256 != sha256Hex(data) || entry.Size != int64(len(data)) {
			t.Fatalf("manifest checksum/size wrong for %s: %+v", entry.Path, entry)
		}
		line := entry.SHA256 + "  " + entry.Path + "\n"
		if !strings.Contains(string(checksums), line) {
			t.Fatalf("SHA256SUMS missing entry %q in %q", line, string(checksums))
		}
	}
	if strings.Contains(string(checksums), ".wb-export/") {
		t.Fatalf("SHA256SUMS should only cover exported files: %s", string(checksums))
	}

	// Single regular file source.
	rec = doJSON(t, s, http.MethodPost, "/__export", map[string]any{
		"paths":  []string{"src/note.txt"},
		"format": "tar",
		"output": "dist/note.tar",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("single file export code=%d body=%s", rec.Code, rec.Body.String())
	}
	files = readExportTar(t, filepath.Join(dir, "dist", "note.tar"), "tar")
	if string(files["note.txt"]) != "single file" {
		t.Fatalf("single file archive wrong: %v", keysOf(files))
	}

	// Default output uses PacksDir, inferred format from output extension works,
	// and zstd is used when available.
	rec = doJSON(t, s, http.MethodPost, "/__export", map[string]any{
		"paths":  []string{"src/pkg"},
		"format": "tar.zst",
		"output": "dist/out.tar.zst",
	}, nil)
	if _, err := exec.LookPath("zstd"); err == nil {
		if rec.Code != http.StatusOK {
			t.Fatalf("zstd export code=%d body=%s", rec.Code, rec.Body.String())
		}
		raw, err := os.ReadFile(filepath.Join(dir, "dist", "out.tar.zst"))
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) < 4 || raw[0] != 0x28 || raw[1] != 0xb5 || raw[2] != 0x2f || raw[3] != 0xfd {
			t.Fatalf("zstd archive magic wrong: %x", raw[:min(4, len(raw))])
		}
		zfiles := readExportTar(t, filepath.Join(dir, "dist", "out.tar.zst"), "tar.zst")
		if string(zfiles["pkg/a.txt"]) != "alpha" {
			t.Fatalf("zstd archive contents wrong: %v", keysOf(zfiles))
		}
	} else {
		t.Log("zstd not available; skipping tar.zst export check")
	}
	rec = doJSON(t, s, http.MethodPost, "/__export", map[string]any{
		"paths": []string{"src/pkg"},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("default output export code=%d body=%s", rec.Code, rec.Body.String())
	}
	var defaultResult struct {
		Path   string `json:"path"`
		Format string `json:"format"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &defaultResult); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(defaultResult.Path, s.cfg.PacksDir) || defaultResult.Format != "tar.gz" {
		t.Fatalf("default export result wrong: %+v", defaultResult)
	}
	if _, err := os.Stat(defaultResult.Path); err != nil {
		t.Fatalf("default export archive missing: %v", err)
	}
}

func keysOf(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func findEntry(entries []exportEntry, path string) *exportEntry {
	for i := range entries {
		if entries[i].Path == path {
			return &entries[i]
		}
	}
	return nil
}

func TestExportValidationAndFailures(t *testing.T) {
	s, dir := newTestWbServer(t)
	pkg := filepath.Join(dir, "src", "pkg")
	if err := os.MkdirAll(filepath.Join(pkg, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src2", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src", ".wb-export"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.VolumeName(dir) + string(filepath.Separator)
	tooMany := make([]string, maxExportPaths+1)
	for i := range tooMany {
		tooMany[i] = "src/pkg"
	}

	cases := []struct {
		name string
		body map[string]any
		code int
		file string
	}{
		{"missing paths", map[string]any{}, http.StatusBadRequest, ""},
		{"empty paths", map[string]any{"paths": []string{}}, http.StatusBadRequest, ""},
		{"paths wrong type", map[string]any{"paths": "src/pkg"}, http.StatusBadRequest, ""},
		{"too many paths", map[string]any{"paths": tooMany}, http.StatusBadRequest, ""},
		{"not found", map[string]any{"paths": []string{"src/missing"}}, http.StatusNotFound, ""},
		{"duplicate", map[string]any{"paths": []string{"src/pkg", "src/pkg"}}, http.StatusBadRequest, ""},
		{"nested", map[string]any{"paths": []string{"src/pkg", "src/pkg/sub"}}, http.StatusBadRequest, ""},
		{"duplicate basename", map[string]any{"paths": []string{"src/pkg", "src2/pkg"}}, http.StatusBadRequest, ""},
		{"reserved name", map[string]any{"paths": []string{"src/.wb-export"}}, http.StatusBadRequest, ""},
		{"root path", map[string]any{"paths": []string{root}}, http.StatusBadRequest, ""},
		{"bad format", map[string]any{"paths": []string{"src/pkg"}, "format": "zip"}, http.StatusBadRequest, ""},
		{"output inside source", map[string]any{"paths": []string{"src/pkg"}, "output": "src/pkg/inside.tar.gz"}, http.StatusBadRequest, ""},
		{"output equals source", map[string]any{"paths": []string{"src/pkg/a.txt"}, "output": "src/pkg/a.txt"}, http.StatusBadRequest, ""},
		{"output exists", map[string]any{"paths": []string{"src/pkg"}, "output": "dist/existing.tar.gz"}, http.StatusConflict, "existing.tar.gz"},
		{"sidecar exists", map[string]any{"paths": []string{"src/pkg"}, "output": "dist/side.tar.gz"}, http.StatusConflict, "side.tar.gz.manifest.json"},
	}
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	keep := "keep-me"
	if err := os.WriteFile(filepath.Join(dir, "dist", "existing.tar.gz"), []byte(keep), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "side.tar.gz.manifest.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		rec := doJSON(t, s, http.MethodPost, "/__export", tc.body, nil)
		if rec.Code != tc.code {
			t.Errorf("%s: code=%d want %d body=%s", tc.name, rec.Code, tc.code, rec.Body.String())
		}
	}
	stored, err := os.ReadFile(filepath.Join(dir, "dist", "existing.tar.gz"))
	if err != nil || string(stored) != keep {
		t.Fatalf("existing output was modified: %q err=%v", string(stored), err)
	}
	assertNoExportTemps(t, filepath.Join(dir, "dist"))
	assertNoExportTemps(t, pkg)

	// Missing zstd must produce 501 without leaving partial output.
	t.Setenv("PATH", "")
	rec := doJSON(t, s, http.MethodPost, "/__export", map[string]any{
		"paths":  []string{"src/pkg"},
		"format": "tar.zst",
		"output": "dist/nozstd.tar.zst",
	}, nil)
	if rec.Code != http.StatusNotImplemented || !strings.Contains(rec.Body.String(), "zstd is not installed") {
		t.Fatalf("missing zstd code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "dist", "nozstd.tar.zst")); !os.IsNotExist(err) {
		t.Fatalf("partial archive should not exist: %v", err)
	}

	// Cancelled request must fail cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body := strings.NewReader(`{"paths":["src/pkg"],"output":"dist/cancelled.tar.gz"}`)
	req := httptest.NewRequest(http.MethodPost, "/__export", body).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestTimeout {
		t.Fatalf("cancelled export code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "dist", "cancelled.tar.gz")); !os.IsNotExist(err) {
		t.Fatalf("cancelled export left output: %v", err)
	}
	assertNoExportTemps(t, filepath.Join(dir, "dist"))

	// Expired snapshot timeout returns 504 and leaves no files.
	s.cfg.SnapshotTimeout = 1
	rec = doJSON(t, s, http.MethodPost, "/__export", map[string]any{
		"paths":  []string{"src/pkg"},
		"output": "dist/slow.tar.gz",
	}, nil)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("timed out export code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "dist", "slow.tar.gz")); !os.IsNotExist(err) {
		t.Fatalf("timed out export left output: %v", err)
	}
	assertNoExportTemps(t, filepath.Join(dir, "dist"))
}

func TestExportTokenAndAlias(t *testing.T) {
	s, dir := newTestWbServer(t)
	pkg := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.cfg.Token = "secret"
	rec := doJSON(t, s, http.MethodPost, "/__export", map[string]any{"paths": []string{"pkg"}}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token code=%d want 401", rec.Code)
	}
	rec = doJSON(t, s, http.MethodPost, "/export", map[string]any{"paths": []string{"pkg"}},
		map[string]string{"X-Exec-Token": "secret"})
	if rec.Code != http.StatusOK {
		t.Fatalf("alias export with token code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestExportChecksumLineEscaping(t *testing.T) {
	if got := exportChecksumLine("abc", "pkg/a.txt"); got != "abc  pkg/a.txt\n" {
		t.Fatalf("unexpected plain line %q", got)
	}
	if got := exportChecksumLine("abc", "pkg/a\\b\nc"); got != "\\abc  pkg/a\\\\b\\nc\n" {
		t.Fatalf("unexpected escaped line %q", got)
	}
}
