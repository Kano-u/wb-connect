package wbexec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type packRequest struct {
	Path   string `json:"path"`
	Format string `json:"format"`
	Output string `json:"output"`
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.max {
		remaining := b.max - b.buf.Len()
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return strings.TrimSpace(b.buf.String())
}

func normalizePackFormat(raw, output string) (string, string, error) {
	format := strings.ToLower(strings.TrimSpace(raw))
	if format == "" && output != "" {
		lower := strings.ToLower(output)
		switch {
		case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
			format = "tar.gz"
		case strings.HasSuffix(lower, ".tar.zst"), strings.HasSuffix(lower, ".tzst"):
			format = "tar.zst"
		case strings.HasSuffix(lower, ".tar"):
			format = "tar"
		default:
			format = "tar.gz"
		}
	}
	if format == "" {
		format = "tar.gz"
	}
	switch format {
	case "tgz":
		format = "tar.gz"
	case "tzst":
		format = "tar.zst"
	}
	switch format {
	case "tar.gz", "tar", "tar.zst":
		return format, format, nil
	}
	return "", "", apiErr(http.StatusBadRequest,
		"unsupported pack format %q (supported: tar, tar.gz, tar.zst)", raw)
}

func defaultPackOutput(packsDir, base, ext string) string {
	stamp := time.Now().UTC().Format("20060102T150405Z")
	candidate := filepath.Join(packsDir, fmt.Sprintf("%s-%s.%s", base, stamp, ext))
	for i := 1; ; i++ {
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
		candidate = filepath.Join(packsDir, fmt.Sprintf("%s-%s-%d.%s", base, stamp, i, ext))
	}
}

func pathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// tarWorkDirArgs returns a working directory and an archive path relative to
// it. Running tar with cmd.Dir avoids GNU tar treating Windows drive letters
// (C:\...) as remote host prefixes.
func tarWorkDirArgs(src, archive string) (string, string) {
	parent := filepath.Dir(src)
	archiveArg := archive
	if rel, err := filepath.Rel(parent, archive); err == nil && filepath.VolumeName(rel) == "" {
		archiveArg = filepath.ToSlash(rel)
	}
	return parent, archiveArg
}

func runTar(ctx context.Context, format, src, archive string, stderr io.Writer) error {
	parent, archiveArg := tarWorkDirArgs(src, archive)
	base := filepath.Base(src)
	args := []string{"-c"}
	if format == "tar.gz" {
		args = append(args, "-z")
	}
	args = append(args, "-f", archiveArg, "--", base)
	cmd := exec.CommandContext(ctx, "tar", args...)
	cmd.Dir = parent
	cmd.Stderr = stderr
	return cmd.Run()
}

func packArchive(ctx context.Context, format, src, tmpPath string) error {
	var stderr limitedBuffer
	switch format {
	case "tar", "tar.gz":
		if err := runTar(ctx, format, src, tmpPath, &stderr); err != nil {
			if msg := stderr.String(); msg != "" {
				return fmt.Errorf("%s", msg)
			}
			return err
		}
		return nil
	case "tar.zst":
		if _, err := exec.LookPath("zstd"); err != nil {
			return apiErr(http.StatusNotImplemented, "zstd is not installed")
		}
		tarTmp, err := os.CreateTemp(filepath.Dir(tmpPath), ".wbpack-src-*")
		if err != nil {
			return err
		}
		tarTmpPath := tarTmp.Name()
		_ = tarTmp.Close()
		defer os.Remove(tarTmpPath)
		if err := runTar(ctx, "tar", src, tarTmpPath, &stderr); err != nil {
			if msg := stderr.String(); msg != "" {
				return fmt.Errorf("%s", msg)
			}
			return err
		}
		zstdCmd := exec.CommandContext(ctx, "zstd", "-q", "-f", "-o", tmpPath, tarTmpPath)
		var zstdErr limitedBuffer
		zstdCmd.Stderr = &zstdErr
		if err := zstdCmd.Run(); err != nil {
			if msg := zstdErr.String(); msg != "" {
				return fmt.Errorf("%s", msg)
			}
			return err
		}
		return nil
	default:
		return fmt.Errorf("unsupported format %s", format)
	}
}

// handlePack creates a tar/tar.gz/tar.zst archive of a directory or file using
// system tar/gzip/zstd, streaming to a temporary file and renaming atomically.
func (s *Server) handlePack(r *http.Request) (any, error) {
	if err := s.checkToken(r); err != nil {
		return nil, err
	}
	raw, err := s.readBody(r)
	if err != nil {
		return nil, err
	}
	var req packRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, apiErr(http.StatusBadRequest, "invalid JSON: %v", err)
	}
	if strings.TrimSpace(req.Path) == "" {
		return nil, apiErr(http.StatusBadRequest, "'path' must be a non-empty string")
	}
	src, err := s.resolvePath(req.Path)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, apiErr(http.StatusNotFound, "source path not found: %s", src)
		}
		return nil, apiErr(http.StatusBadRequest, "cannot stat source path: %v", err)
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return nil, apiErr(http.StatusBadRequest, "source path must be a directory or regular file: %s", src)
	}
	format, ext, err := normalizePackFormat(req.Format, req.Output)
	if err != nil {
		return nil, err
	}
	output := strings.TrimSpace(req.Output)
	if output == "" {
		output = defaultPackOutput(s.cfg.PacksDir, filepath.Base(src), ext)
	} else {
		output, err = s.resolvePath(output)
		if err != nil {
			return nil, err
		}
	}
	if fi.IsDir() && pathWithin(src, output) {
		return nil, apiErr(http.StatusBadRequest, "output must not be inside the packed directory: %s", output)
	}
	if output == src {
		return nil, apiErr(http.StatusBadRequest, "output must differ from source path")
	}
	parent := filepath.Dir(output)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, apiErr(http.StatusBadRequest, "cannot create output directory: %v", err)
	}
	tmp, err := os.CreateTemp(parent, ".wbpack-*")
	if err != nil {
		return nil, apiErr(http.StatusBadRequest, "cannot create temporary archive: %v", err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()
	started := time.Now()
	if err := packArchive(r.Context(), format, src, tmpPath); err != nil {
		var ae *ApiError
		if asApiError(err, &ae) {
			return nil, err
		}
		return nil, apiErr(http.StatusInternalServerError, "pack failed: %v", err)
	}
	if err := os.Rename(tmpPath, output); err != nil {
		return nil, apiErr(http.StatusInternalServerError, "cannot move archive into place: %v", err)
	}
	tmpPath = ""
	sha, size, err := hashFileSHA256(output)
	if err != nil {
		return nil, apiErr(http.StatusInternalServerError, "cannot hash archive: %v", err)
	}
	return map[string]any{
		"ok":          true,
		"path":        output,
		"source":      src,
		"format":      format,
		"size":        size,
		"sha256":      sha,
		"duration_ms": time.Since(started).Milliseconds(),
	}, nil
}

func asApiError(err error, target **ApiError) bool {
	if err == nil {
		return false
	}
	ae, ok := err.(*ApiError)
	if !ok {
		return false
	}
	*target = ae
	return true
}
