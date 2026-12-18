package wbexec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const maxArtifactSpecs = 32

// artifactSpec is a job artifact declaration: either a bare path string or an
// object {"path": "...", "name": "..."}. Relative paths resolve against the
// job's working directory.
type artifactSpec struct {
	Path string `json:"path"`
	Name string `json:"name,omitempty"`
}

func (a *artifactSpec) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return fmt.Errorf("must be a string or object")
	}
	if trimmed[0] == '"' {
		var p string
		if err := json.Unmarshal(trimmed, &p); err != nil {
			return err
		}
		a.Path = p
		a.Name = ""
		return nil
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("must be a string or object")
	}
	type plain artifactSpec
	var v plain
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	*a = artifactSpec(v)
	return nil
}

func validateArtifactName(name string) error {
	if name == "" || strings.TrimSpace(name) == "" {
		return fmt.Errorf("must be a non-empty string")
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\") || strings.ContainsRune(name, 0) {
		return fmt.Errorf("must be a simple file name without path separators")
	}
	if len(name) > 200 {
		return fmt.Errorf("is too long")
	}
	return nil
}

func parseArtifactSpecs(raw json.RawMessage) ([]artifactSpec, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, apiErr(http.StatusBadRequest,
			"'artifacts' must be an array of path strings or {path, name} objects")
	}
	if len(items) > maxArtifactSpecs {
		return nil, apiErr(http.StatusBadRequest, "'artifacts' has too many entries (max %d)", maxArtifactSpecs)
	}
	specs := make([]artifactSpec, 0, len(items))
	for i, item := range items {
		var spec artifactSpec
		if err := json.Unmarshal(item, &spec); err != nil {
			return nil, apiErr(http.StatusBadRequest, "'artifacts[%d]' %v", i, err)
		}
		if strings.TrimSpace(spec.Path) == "" {
			return nil, apiErr(http.StatusBadRequest, "'artifacts[%d].path' must be a non-empty string", i)
		}
		if strings.ContainsRune(spec.Path, 0) {
			return nil, apiErr(http.StatusBadRequest, "'artifacts[%d].path' must not contain NUL bytes", i)
		}
		if spec.Name != "" {
			if err := validateArtifactName(spec.Name); err != nil {
				return nil, apiErr(http.StatusBadRequest, "'artifacts[%d].name' %v", i, err)
			}
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

type resolvedArtifactSpec struct {
	Path string
	Name string
}

func (s *Server) resolveArtifactSpecs(specs []artifactSpec, cwd string) ([]resolvedArtifactSpec, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	seen := make(map[string]int, len(specs))
	out := make([]resolvedArtifactSpec, 0, len(specs))
	for i, spec := range specs {
		path := expandHome(strings.TrimSpace(spec.Path))
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, apiErr(http.StatusBadRequest, "'artifacts[%d].path' is invalid: %v", i, err)
		}
		name := spec.Name
		if name == "" {
			name = filepath.Base(filepath.Clean(abs))
		}
		if err := validateArtifactName(name); err != nil {
			if spec.Name == "" {
				return nil, apiErr(http.StatusBadRequest,
					"'artifacts[%d]' needs an explicit 'name' for path %s", i, abs)
			}
			return nil, apiErr(http.StatusBadRequest, "'artifacts[%d].name' %v", i, err)
		}
		if prev, ok := seen[name]; ok {
			return nil, apiErr(http.StatusBadRequest,
				"'artifacts[%d].name' duplicates artifacts[%d] name %q", i, prev, name)
		}
		seen[name] = i
		out = append(out, resolvedArtifactSpec{Path: abs, Name: name})
	}
	return out, nil
}

type jobArtifact struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// storedArtifactPath maps an artifact name to a path under artifactsRoot while
// rejecting traversal and absolute paths.
func storedArtifactPath(artifactsRoot, name string) (string, bool) {
	if name == "" || strings.ContainsRune(name, 0) || strings.Contains(name, "\\") {
		return "", false
	}
	if strings.HasPrefix(name, "/") {
		return "", false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	dest := filepath.Join(artifactsRoot, filepath.FromSlash(name))
	if !pathWithin(artifactsRoot, dest) {
		return "", false
	}
	return dest, true
}

func storeArtifact(src, destRoot, name string) (jobArtifact, error) {
	dest, ok := storedArtifactPath(destRoot, name)
	if !ok {
		return jobArtifact{}, fmt.Errorf("invalid artifact name %q", name)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return jobArtifact{}, err
	}
	if err := os.Link(src, dest); err != nil {
		if copyErr := copyFileStream(src, dest); copyErr != nil {
			return jobArtifact{}, copyErr
		}
	}
	sha, size, err := hashFileSHA256(dest)
	if err != nil {
		return jobArtifact{}, err
	}
	return jobArtifact{Name: name, Size: size, SHA256: sha}, nil
}

func copyFileStream(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	buf := make([]byte, 64*1024)
	_, copyErr := io.CopyBuffer(out, in, buf)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dest)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return closeErr
	}
	return nil
}

// collectJobArtifacts copies declared artifact files into <jobDir>/artifacts
// (hard link when possible) and computes size + SHA-256 for each.
func collectJobArtifacts(specs []resolvedArtifactSpec, jobDir string) ([]jobArtifact, []string) {
	if len(specs) == 0 {
		return nil, nil
	}
	destRoot := filepath.Join(jobDir, "artifacts")
	var artifacts []jobArtifact
	var errs []string
	for _, spec := range specs {
		fi, err := os.Stat(spec.Path)
		if err != nil {
			if os.IsNotExist(err) {
				errs = append(errs, fmt.Sprintf("artifact path not found: %s", spec.Path))
			} else {
				errs = append(errs, fmt.Sprintf("cannot stat artifact path %s: %v", spec.Path, err))
			}
			continue
		}
		if fi.IsDir() {
			walkErr := filepath.WalkDir(spec.Path, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					errs = append(errs, fmt.Sprintf("cannot read %s: %v", p, err))
					return nil
				}
				if d.IsDir() {
					return nil
				}
				if !d.Type().IsRegular() {
					return nil
				}
				rel, err := filepath.Rel(spec.Path, p)
				if err != nil {
					errs = append(errs, fmt.Sprintf("cannot resolve %s: %v", p, err))
					return nil
				}
				name := spec.Name + "/" + filepath.ToSlash(rel)
				art, err := storeArtifact(p, destRoot, name)
				if err != nil {
					errs = append(errs, fmt.Sprintf("cannot store artifact %s: %v", name, err))
					return nil
				}
				artifacts = append(artifacts, art)
				return nil
			})
			if walkErr != nil {
				errs = append(errs, fmt.Sprintf("cannot walk artifact path %s: %v", spec.Path, walkErr))
			}
			continue
		}
		if !fi.Mode().IsRegular() {
			errs = append(errs, fmt.Sprintf("artifact path is not a regular file or directory: %s", spec.Path))
			continue
		}
		art, err := storeArtifact(spec.Path, destRoot, spec.Name)
		if err != nil {
			errs = append(errs, fmt.Sprintf("cannot store artifact %s: %v", spec.Name, err))
			continue
		}
		artifacts = append(artifacts, art)
	}
	sort.Slice(artifacts, func(i, j int) bool { return artifacts[i].Name < artifacts[j].Name })
	return artifacts, errs
}
