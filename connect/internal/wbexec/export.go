package wbexec

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxExportPaths        = 32
	exportMetadataDir     = ".wb-export"
	exportManifestName    = "manifest.json"
	exportChecksumsName   = "SHA256SUMS"
	defaultExportTimeout  = 10 * time.Minute
	exportManifestSchema  = 1
	exportCopyBufferBytes = 64 * 1024
)

type exportRequest struct {
	Paths  []string `json:"paths"`
	Format string   `json:"format"`
	Output string   `json:"output"`
}

type exportSourceSpec struct {
	path  string
	root  string
	isDir bool
}

type exportManifest struct {
	Schema    int                `json:"schema"`
	CreatedAt string             `json:"created_at"`
	Format    string             `json:"format"`
	Sources   []exportSource     `json:"sources"`
	Summary   exportSummary      `json:"summary"`
	Entries   []exportEntry      `json:"entries"`
	Skipped   []exportSkipped    `json:"skipped,omitempty"`
	Archive   *exportArchiveInfo `json:"archive,omitempty"`
}

type exportSource struct {
	Path string `json:"path"`
	Root string `json:"root"`
}

type exportSummary struct {
	Files       int   `json:"files"`
	Directories int   `json:"directories"`
	Symlinks    int   `json:"symlinks"`
	Skipped     int   `json:"skipped"`
	TotalBytes  int64 `json:"total_bytes"`
}

type exportEntry struct {
	Path       string `json:"path"`
	Type       string `json:"type"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256,omitempty"`
	LinkTarget string `json:"link_target,omitempty"`
	Mode       string `json:"mode"`
	ModTime    string `json:"mtime"`
}

type exportSkipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type exportArchiveInfo struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func isFilesystemRoot(path string) bool {
	return filepath.Dir(path) == path
}

func statExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// exportArchiveWriter streams tar data into the requested format. tar and
// tar.gz are written in-process; tar.zst is piped through the system zstd
// binary so the project keeps no external Go dependencies.
type exportArchiveWriter struct {
	file    *os.File
	tarw    *tar.Writer
	gz      *gzip.Writer
	zstdCmd *exec.Cmd
	zstdIn  io.WriteCloser
	stderr  limitedBuffer
	closed  bool
}

func newExportArchiveWriter(ctx context.Context, format string, file *os.File) (*exportArchiveWriter, error) {
	w := &exportArchiveWriter{file: file}
	var out io.Writer = file
	switch format {
	case "tar":
	case "tar.gz":
		w.gz = gzip.NewWriter(file)
		out = w.gz
	case "tar.zst":
		cmd := exec.CommandContext(ctx, "zstd", "-q", "-c")
		cmd.Stdout = file
		cmd.Stderr = &w.stderr
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("cannot start zstd: %v", err)
		}
		w.zstdCmd = cmd
		w.zstdIn = stdin
		out = stdin
	default:
		return nil, fmt.Errorf("unsupported exporter format %s", format)
	}
	w.tarw = tar.NewWriter(out)
	return w, nil
}

func (w *exportArchiveWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	var firstErr error
	if w.tarw != nil {
		if err := w.tarw.Close(); err != nil {
			firstErr = err
		}
	}
	if w.gz != nil {
		if err := w.gz.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if w.zstdIn != nil {
		if err := w.zstdIn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if w.zstdCmd != nil {
		if err := w.zstdCmd.Wait(); err != nil && firstErr == nil {
			if msg := w.stderr.String(); msg != "" {
				firstErr = errors.New(msg)
			} else {
				firstErr = err
			}
		}
	}
	if err := w.file.Sync(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := w.file.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// Abort stops the compression process and closes the temporary file without
// finalizing the archive. It is safe to call after Close.
func (w *exportArchiveWriter) Abort() {
	if w.closed {
		return
	}
	w.closed = true
	if w.zstdIn != nil {
		_ = w.zstdIn.Close()
	}
	if w.zstdCmd != nil {
		if w.zstdCmd.Process != nil {
			_ = w.zstdCmd.Process.Kill()
		}
		_ = w.zstdCmd.Wait()
	}
	if w.file != nil {
		_ = w.file.Close()
	}
}

type exportBuilder struct {
	tw      *tar.Writer
	ctx     context.Context
	entries []exportEntry
	skipped []exportSkipped
	summary exportSummary
}

func (b *exportBuilder) writeEntryHeader(hdr *tar.Header) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if err := b.tw.WriteHeader(hdr); err != nil {
		return err
	}
	return nil
}

func (b *exportBuilder) writeTarBytes(name string, data []byte, now time.Time) error {
	hdr := &tar.Header{
		Name:     name,
		Mode:     0o644,
		Size:     int64(len(data)),
		ModTime:  now,
		Typeflag: tar.TypeReg,
	}
	if err := b.writeEntryHeader(hdr); err != nil {
		return err
	}
	_, err := b.tw.Write(data)
	return err
}

func modePermString(fi os.FileInfo) string {
	return fmt.Sprintf("%04o", fi.Mode().Perm())
}

func (b *exportBuilder) addDirectory(name, archiveName string, fi os.FileInfo) error {
	if !strings.HasSuffix(archiveName, "/") {
		archiveName += "/"
	}
	hdr := &tar.Header{
		Name:     archiveName,
		Mode:     int64(fi.Mode().Perm()),
		ModTime:  fi.ModTime(),
		Typeflag: tar.TypeDir,
	}
	if err := b.writeEntryHeader(hdr); err != nil {
		return err
	}
	b.entries = append(b.entries, exportEntry{
		Path:    name,
		Type:    "dir",
		Mode:    modePermString(fi),
		ModTime: fi.ModTime().UTC().Format(time.RFC3339),
	})
	b.summary.Directories++
	return nil
}

func (b *exportBuilder) addSymlink(name, archiveName, target string, fi os.FileInfo) error {
	hdr := &tar.Header{
		Name:     archiveName,
		Mode:     int64(fi.Mode().Perm()),
		ModTime:  fi.ModTime(),
		Typeflag: tar.TypeSymlink,
		Linkname: target,
	}
	if err := b.writeEntryHeader(hdr); err != nil {
		return err
	}
	b.entries = append(b.entries, exportEntry{
		Path:       name,
		Type:       "symlink",
		LinkTarget: target,
		Mode:       modePermString(fi),
		ModTime:    fi.ModTime().UTC().Format(time.RFC3339),
	})
	b.summary.Symlinks++
	return nil
}

func (b *exportBuilder) addSpecial(name, reason string) {
	b.skipped = append(b.skipped, exportSkipped{Path: name, Reason: reason})
	b.summary.Skipped++
}

func (b *exportBuilder) addRegularFile(ctx context.Context, name, archiveName, path string, fi os.FileInfo) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	hdr := &tar.Header{
		Name:     archiveName,
		Mode:     int64(fi.Mode().Perm()),
		Size:     fi.Size(),
		ModTime:  fi.ModTime(),
		Typeflag: tar.TypeReg,
	}
	if err := b.writeEntryHeader(hdr); err != nil {
		return err
	}
	hasher := sha256.New()
	buf := make([]byte, exportCopyBufferBytes)
	var written int64
	for written < fi.Size() {
		if err := ctx.Err(); err != nil {
			return err
		}
		want := int64(len(buf))
		if remaining := fi.Size() - written; remaining < want {
			want = remaining
		}
		n, rerr := f.Read(buf[:want])
		if n > 0 {
			if _, werr := b.tw.Write(buf[:n]); werr != nil {
				return werr
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if written != fi.Size() {
		return fmt.Errorf("file changed while exporting (expected %d bytes, read %d): %s", fi.Size(), written, path)
	}
	b.entries = append(b.entries, exportEntry{
		Path:    name,
		Type:    "file",
		Size:    written,
		SHA256:  hex.EncodeToString(hasher.Sum(nil)),
		Mode:    modePermString(fi),
		ModTime: fi.ModTime().UTC().Format(time.RFC3339),
	})
	b.summary.Files++
	b.summary.TotalBytes += written
	return nil
}

func (b *exportBuilder) addPath(ctx context.Context, name, archiveName, path string, fi os.FileInfo) error {
	mode := fi.Mode()
	switch {
	case mode.IsDir():
		return b.addDirectory(name, archiveName, fi)
	case mode&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		return b.addSymlink(name, archiveName, target, fi)
	case mode.IsRegular():
		return b.addRegularFile(ctx, name, archiveName, path, fi)
	default:
		b.addSpecial(name, "unsupported file type")
		return nil
	}
}

func (b *exportBuilder) addSource(ctx context.Context, src exportSourceSpec) error {
	fi, err := os.Stat(src.path)
	if err != nil {
		return err
	}
	if !src.isDir {
		return b.addPath(ctx, src.root, src.root, src.path, fi)
	}
	if err := b.addDirectory(src.root, src.root, fi); err != nil {
		return err
	}
	return filepath.WalkDir(src.path, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == src.path {
			return nil
		}
		rel, err := filepath.Rel(src.path, p)
		if err != nil {
			return err
		}
		name := src.root + "/" + filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		return b.addPath(ctx, name, name, p, info)
	})
}

func exportChecksumLine(sum, name string) string {
	if strings.ContainsAny(name, "\\\n") {
		escaped := strings.ReplaceAll(name, "\\", "\\\\")
		escaped = strings.ReplaceAll(escaped, "\n", "\\n")
		return "\\" + sum + "  " + escaped + "\n"
	}
	return sum + "  " + name + "\n"
}

func marshalExportManifest(m exportManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func (s *Server) resolveExportSources(paths []string) ([]exportSourceSpec, error) {
	sources := make([]exportSourceSpec, 0, len(paths))
	seenPaths := make(map[string]bool, len(paths))
	seenRoots := make(map[string]string, len(paths))
	for i, rawPath := range paths {
		if strings.TrimSpace(rawPath) == "" {
			return nil, apiErr(http.StatusBadRequest, "'paths[%d]' must be a non-empty string", i)
		}
		src, err := s.resolvePath(rawPath)
		if err != nil {
			var ae *ApiError
			if asApiError(err, &ae) {
				return nil, apiErr(http.StatusBadRequest, "'paths[%d]': %s", i, ae.Message)
			}
			return nil, apiErr(http.StatusBadRequest, "'paths[%d]' is invalid: %v", i, err)
		}
		if isFilesystemRoot(src) {
			return nil, apiErr(http.StatusBadRequest, "refusing to export filesystem root: %s", src)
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
		if seenPaths[src] {
			return nil, apiErr(http.StatusBadRequest, "duplicate source path: %s", src)
		}
		root := filepath.Base(src)
		if root == exportMetadataDir {
			return nil, apiErr(http.StatusBadRequest, "source name %q is reserved for export metadata", root)
		}
		if prev, ok := seenRoots[root]; ok {
			return nil, apiErr(http.StatusBadRequest, "source paths %s and %s share archive name %q", prev, src, root)
		}
		for _, prev := range sources {
			if (prev.isDir && pathWithin(prev.path, src)) || (fi.IsDir() && pathWithin(src, prev.path)) {
				return nil, apiErr(http.StatusBadRequest, "source paths must not overlap: %s and %s", prev.path, src)
			}
		}
		seenPaths[src] = true
		seenRoots[root] = src
		sources = append(sources, exportSourceSpec{path: src, root: root, isDir: fi.IsDir()})
	}
	return sources, nil
}

func exportError(ctx context.Context, timeout time.Duration, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return apiErr(http.StatusGatewayTimeout, "export timed out after %s", timeout)
		}
		return apiErr(http.StatusRequestTimeout, "export cancelled")
	}
	var ae *ApiError
	if asApiError(err, &ae) {
		return err
	}
	return apiErr(http.StatusInternalServerError, "export failed: %v", err)
}

// handleExport writes explicit directories/files to a tar/tar.gz/tar.zst
// archive with an embedded manifest and per-file checksums, plus sidecar
// manifest and archive-checksum files. It never scans the workdir by default.
func (s *Server) handleExport(r *http.Request) (any, error) {
	if err := s.checkToken(r); err != nil {
		return nil, err
	}
	raw, err := s.readBody(r)
	if err != nil {
		return nil, err
	}
	var req exportRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, apiErr(http.StatusBadRequest, "invalid JSON: %v", err)
	}
	if len(req.Paths) == 0 {
		return nil, apiErr(http.StatusBadRequest, "'paths' must be a non-empty array of paths")
	}
	if len(req.Paths) > maxExportPaths {
		return nil, apiErr(http.StatusBadRequest, "'paths' has too many entries (max %d)", maxExportPaths)
	}
	format, ext, err := normalizePackFormat(req.Format, req.Output)
	if err != nil {
		return nil, err
	}
	if format == "tar.zst" {
		if _, err := exec.LookPath("zstd"); err != nil {
			return nil, apiErr(http.StatusNotImplemented, "zstd is not installed")
		}
	}
	sources, err := s.resolveExportSources(req.Paths)
	if err != nil {
		return nil, err
	}

	output := strings.TrimSpace(req.Output)
	if output == "" {
		base := "export"
		if len(sources) == 1 {
			base = sources[0].root
		}
		output = defaultPackOutput(s.cfg.PacksDir, base, ext)
	} else {
		resolved, err := s.resolvePath(output)
		if err != nil {
			return nil, err
		}
		output = resolved
	}
	manifestPath := output + ".manifest.json"
	checksumsPath := output + ".sha256"
	for _, src := range sources {
		if output == src.path {
			return nil, apiErr(http.StatusBadRequest, "output must differ from source path")
		}
		if src.isDir && pathWithin(src.path, output) {
			return nil, apiErr(http.StatusBadRequest, "output must not be inside an exported directory: %s", output)
		}
	}
	for _, existing := range []string{output, manifestPath, checksumsPath} {
		ok, err := statExists(existing)
		if err != nil {
			return nil, apiErr(http.StatusBadRequest, "cannot check output path: %v", err)
		}
		if ok {
			return nil, apiErr(http.StatusConflict, "output already exists: %s", existing)
		}
	}

	parent := filepath.Dir(output)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, apiErr(http.StatusBadRequest, "cannot create output directory: %v", err)
	}
	timeout := s.cfg.SnapshotTimeout
	if timeout <= 0 {
		timeout = defaultExportTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	tmpArchive, err := os.CreateTemp(parent, ".wbexport-*")
	if err != nil {
		return nil, apiErr(http.StatusBadRequest, "cannot create temporary archive: %v", err)
	}
	tmpArchivePath := tmpArchive.Name()
	tmpArchiveClosed := false
	defer func() {
		if !tmpArchiveClosed {
			_ = tmpArchive.Close()
		}
		_ = os.Remove(tmpArchivePath)
	}()
	writer, err := newExportArchiveWriter(ctx, format, tmpArchive)
	if err != nil {
		return nil, exportError(ctx, timeout, err)
	}
	started := time.Now()
	builder := &exportBuilder{tw: writer.tarw, ctx: ctx}
	for _, src := range sources {
		if err := builder.addSource(ctx, src); err != nil {
			writer.Abort()
			tmpArchiveClosed = true
			return nil, exportError(ctx, timeout, err)
		}
	}

	now := time.Now().UTC()
	manifest := exportManifest{
		Schema:    exportManifestSchema,
		CreatedAt: now.Format(time.RFC3339),
		Format:    format,
		Sources:   make([]exportSource, 0, len(sources)),
		Summary:   builder.summary,
		Entries:   builder.entries,
		Skipped:   builder.skipped,
	}
	for _, src := range sources {
		manifest.Sources = append(manifest.Sources, exportSource{Path: src.path, Root: src.root})
	}
	if manifest.Entries == nil {
		manifest.Entries = []exportEntry{}
	}
	var checksums strings.Builder
	for _, entry := range builder.entries {
		if entry.Type == "file" {
			checksums.WriteString(exportChecksumLine(entry.SHA256, entry.Path))
		}
	}
	metaDirHeader := &tar.Header{
		Name:     exportMetadataDir + "/",
		Mode:     0o755,
		ModTime:  now,
		Typeflag: tar.TypeDir,
	}
	if err := builder.writeEntryHeader(metaDirHeader); err != nil {
		writer.Abort()
		tmpArchiveClosed = true
		return nil, exportError(ctx, timeout, err)
	}
	embeddedManifest, err := marshalExportManifest(manifest)
	if err != nil {
		writer.Abort()
		tmpArchiveClosed = true
		return nil, exportError(ctx, timeout, err)
	}
	if err := builder.writeTarBytes(exportMetadataDir+"/"+exportManifestName, embeddedManifest, now); err != nil {
		writer.Abort()
		tmpArchiveClosed = true
		return nil, exportError(ctx, timeout, err)
	}
	if err := builder.writeTarBytes(exportMetadataDir+"/"+exportChecksumsName, []byte(checksums.String()), now); err != nil {
		writer.Abort()
		tmpArchiveClosed = true
		return nil, exportError(ctx, timeout, err)
	}
	if err := writer.Close(); err != nil {
		tmpArchiveClosed = true
		return nil, exportError(ctx, timeout, err)
	}
	tmpArchiveClosed = true

	archiveSHA, archiveSize, err := hashFileSHA256(tmpArchivePath)
	if err != nil {
		return nil, exportError(ctx, timeout, fmt.Errorf("cannot hash archive: %v", err))
	}
	manifest.Archive = &exportArchiveInfo{
		Name:   filepath.Base(output),
		Size:   archiveSize,
		SHA256: archiveSHA,
	}
	sidecarManifest, err := marshalExportManifest(manifest)
	if err != nil {
		return nil, exportError(ctx, timeout, err)
	}
	sidecarChecksums := exportChecksumLine(archiveSHA, filepath.Base(output))

	writeTempSidecar := func(data string) (string, error) {
		f, err := os.CreateTemp(parent, ".wbexport-*")
		if err != nil {
			return "", err
		}
		name := f.Name()
		if _, err := f.WriteString(data); err != nil {
			_ = f.Close()
			_ = os.Remove(name)
			return "", err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(name)
			return "", err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(name)
			return "", err
		}
		_ = os.Chmod(name, 0o644)
		return name, nil
	}
	tmpManifest, err := writeTempSidecar(string(sidecarManifest))
	if err != nil {
		return nil, exportError(ctx, timeout, fmt.Errorf("cannot write manifest sidecar: %v", err))
	}
	defer os.Remove(tmpManifest)
	tmpChecksums, err := writeTempSidecar(sidecarChecksums)
	if err != nil {
		return nil, exportError(ctx, timeout, fmt.Errorf("cannot write checksum sidecar: %v", err))
	}
	defer os.Remove(tmpChecksums)

	for _, existing := range []string{output, manifestPath, checksumsPath} {
		ok, err := statExists(existing)
		if err != nil {
			return nil, exportError(ctx, timeout, fmt.Errorf("cannot check output path: %v", err))
		}
		if ok {
			return nil, apiErr(http.StatusConflict, "output already exists: %s", existing)
		}
	}
	if err := os.Rename(tmpManifest, manifestPath); err != nil {
		return nil, exportError(ctx, timeout, fmt.Errorf("cannot move manifest sidecar into place: %v", err))
	}
	if err := os.Rename(tmpChecksums, checksumsPath); err != nil {
		_ = os.Remove(manifestPath)
		return nil, exportError(ctx, timeout, fmt.Errorf("cannot move checksum sidecar into place: %v", err))
	}
	if err := os.Rename(tmpArchivePath, output); err != nil {
		_ = os.Remove(manifestPath)
		_ = os.Remove(checksumsPath)
		return nil, exportError(ctx, timeout, fmt.Errorf("cannot move archive into place: %v", err))
	}

	sourcePaths := make([]string, 0, len(sources))
	for _, src := range sources {
		sourcePaths = append(sourcePaths, src.path)
	}
	return map[string]any{
		"ok":             true,
		"path":           output,
		"sources":        sourcePaths,
		"format":         format,
		"size":           archiveSize,
		"sha256":         archiveSHA,
		"manifest_path":  manifestPath,
		"checksums_path": checksumsPath,
		"files":          builder.summary.Files,
		"directories":    builder.summary.Directories,
		"symlinks":       builder.summary.Symlinks,
		"skipped":        builder.summary.Skipped,
		"bytes":          builder.summary.TotalBytes,
		"duration_ms":    time.Since(started).Milliseconds(),
	}, nil
}
