package wbexec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadStreamsToTempAndVerifiesChecksum(t *testing.T) {
	s, dir := newTestWbServer(t)
	s.cfg.MaxUpload = 8 * 1024 * 1024
	payload := bytes.Repeat([]byte("0123456789abcdef"), 128*1024) // 2 MiB
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	var probed bool
	reader := &chunkProbeReader{
		data:  payload,
		chunk: 512 * 1024,
		onChunk: func() {
			entries, err := os.ReadDir(filepath.Join(dir, "nested"))
			if err != nil {
				return
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".wbupload.") {
					probed = true
				}
			}
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/__upload?path=nested/big.bin", nil)
	req.Body = io.NopCloser(reader)
	req.ContentLength = int64(len(payload))
	req.Header.Set("X-Upload-SHA256", hexSum)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !probed {
		t.Fatal("upload did not create the temporary file before the body was fully read")
	}
	var resp struct {
		OK     bool   `json:"ok"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Size != int64(len(payload)) || resp.SHA256 != hexSum {
		t.Fatalf("unexpected upload response: %+v", resp)
	}
	content, err := os.ReadFile(filepath.Join(dir, "nested", "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, payload) {
		t.Fatal("uploaded content mismatch")
	}

	// Query-string checksum works as well; a wrong checksum must not replace the target.
	req = httptest.NewRequest(http.MethodPost, "/__upload?path=sum.txt&sha256="+hexSum, bytes.NewReader(payload))
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("query checksum upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	wrong := strings.Repeat("0", 64)
	req = httptest.NewRequest(http.MethodPost, "/__upload?path=nested/big.bin", bytes.NewReader(payload))
	req.Header.Set("X-Upload-SHA256", wrong)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "checksum mismatch") {
		t.Fatalf("checksum mismatch code=%d body=%s", rec.Code, rec.Body.String())
	}
	content, _ = os.ReadFile(filepath.Join(dir, "nested", "big.bin"))
	if !bytes.Equal(content, payload) {
		t.Fatal("checksum mismatch must not replace the existing target")
	}
	req = httptest.NewRequest(http.MethodPost, "/__upload?path=badsha.txt", bytes.NewReader(payload))
	req.Header.Set("X-Upload-SHA256", "not-hex")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid checksum header code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "badsha.txt")); !os.IsNotExist(err) {
		t.Fatal("invalid checksum upload must not create target")
	}
}

type chunkProbeReader struct {
	data    []byte
	chunk   int
	offset  int
	onChunk func()
}

func (r *chunkProbeReader) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := r.chunk
	if n > len(p) {
		n = len(p)
	}
	remaining := len(r.data) - r.offset
	if n > remaining {
		n = remaining
	}
	copy(p, r.data[r.offset:r.offset+n])
	r.offset += n
	if r.onChunk != nil {
		r.onChunk()
	}
	return n, nil
}

func TestUploadInterruptedLeavesNoTargetOrTemp(t *testing.T) {
	s, dir := newTestWbServer(t)
	target := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(target, []byte("old-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/__upload?path=keep.txt", strings.NewReader("partial"))
	req.ContentLength = 64 // claim more bytes than the body provides
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "truncated") {
		t.Fatalf("truncated upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "old-content" {
		t.Fatalf("interrupted upload replaced target: %q", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".wbupload.") {
			t.Fatalf("temporary upload file was not cleaned up: %s", entry.Name())
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/__upload?path=brandnew.txt", strings.NewReader("partial"))
	req.ContentLength = 64
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("truncated new upload code=%d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "brandnew.txt")); !os.IsNotExist(err) {
		t.Fatal("interrupted upload must not leave a target file")
	}
}

func TestDownloadRangeAndHead(t *testing.T) {
	s, dir := newTestWbServer(t)
	payload := []byte("0123456789abcdefghij")
	if err := os.WriteFile(filepath.Join(dir, "range.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/__download?path=range.bin", nil)
	req.Header.Set("Range", "bytes=5-9")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("range code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "56789" {
		t.Fatalf("range body=%q", rec.Body.String())
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 5-9/20" {
		t.Fatalf("Content-Range=%q", cr)
	}
	if ar := rec.Header().Get("Accept-Ranges"); ar != "bytes" {
		t.Fatalf("Accept-Ranges=%q", ar)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "range.bin") {
		t.Fatalf("Content-Disposition=%q", cd)
	}

	req = httptest.NewRequest(http.MethodGet, "/__download?path=range.bin", nil)
	req.Header.Set("Range", "bytes=15-")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "fghij" {
		t.Fatalf("open range code=%d body=%q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/__download?path=range.bin", nil)
	req.Header.Set("Range", "bytes=-4")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "ghij" {
		t.Fatalf("suffix range code=%d body=%q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/__download?path=range.bin", nil)
	req.Header.Set("Range", "bytes=100-200")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range code=%d want 416", rec.Code)
	}

	req = httptest.NewRequest(http.MethodHead, "/__download?path=range.bin", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "20" {
		t.Fatalf("HEAD code=%d len=%d headers=%v body=%q", rec.Code, rec.Body.Len(), rec.Header(), rec.Body.String())
	}
}
