package wbexec

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	maxSyncExcludes        = 64
	maxSyncRemoteLen       = 4096
	defaultSyncTimeout     = 10 * time.Minute
	syncOutputLimit        = 16 * 1024
	syncTailBytes          = 64 * 1024
	syncErrorTailBytes     = 2000
	syncRcloneRemoteName   = "wb-sync"
	syncRcloneConfigHeader = "[wb-sync]\n"
)

type syncRequest struct {
	Path      string            `json:"path"`
	Remote    string            `json:"remote"`
	Direction string            `json:"direction"`
	Tool      string            `json:"tool"`
	Delete    bool              `json:"delete"`
	DryRun    bool              `json:"dry_run"`
	Exclude   []string          `json:"exclude"`
	Config    string            `json:"config"`
	SSHKey    string            `json:"ssh_key"`
	SSHPort   int               `json:"ssh_port"`
	Auth      map[string]string `json:"auth"`
}

type syncSummary struct {
	Files            int     `json:"files"`
	Created          int     `json:"created"`
	Deleted          int     `json:"deleted"`
	TransferredFiles int     `json:"transferred_files"`
	TotalBytes       int64   `json:"total_bytes"`
	TransferredBytes int64   `json:"transferred_bytes"`
	LiteralBytes     int64   `json:"literal_bytes"`
	Checks           int     `json:"checks,omitempty"`
	Speedup          float64 `json:"speedup,omitempty"`
}

type syncResult struct {
	OK         bool        `json:"ok"`
	Tool       string      `json:"tool"`
	Direction  string      `json:"direction"`
	Path       string      `json:"path"`
	Remote     string      `json:"remote"`
	Delete     bool        `json:"delete"`
	DryRun     bool        `json:"dry_run"`
	Summary    syncSummary `json:"summary"`
	Output     string      `json:"output,omitempty"`
	DurationMS int64       `json:"duration_ms"`
}

// syncTarget is the result of adapting a user-supplied remote address into
// concrete arguments for rsync or rclone.
type syncTarget struct {
	tool       string
	remote     string
	display    string
	localPath  string
	rsh        string
	env        map[string]string
	configPath string
	tempConfig string
}

func (t *syncTarget) cleanup() {
	if t != nil && t.tempConfig != "" {
		_ = os.Remove(t.tempConfig)
		t.tempConfig = ""
	}
}

// tailBuffer keeps only the last max bytes written to it so tool output stays
// bounded while still preserving final stats and error messages.
type tailBuffer struct {
	buf []byte
	max int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 {
		b.max = syncTailBytes
	}
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max*2 {
		trimmed := make([]byte, b.max)
		copy(trimmed, b.buf[len(b.buf)-b.max:])
		b.buf = trimmed
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	if b.max <= 0 {
		b.max = syncTailBytes
	}
	data := b.buf
	if len(data) > b.max {
		data = data[len(data)-b.max:]
	}
	return strings.ToValidUTF8(string(data), "\uFFFD")
}

var syncURLCredentialsRE = regexp.MustCompile(`(://)[^/@\s]+@`)

func redactSyncRemote(raw string) string {
	return syncURLCredentialsRE.ReplaceAllString(raw, "${1}")
}

func redactSyncText(text string, req *syncRequest, target *syncTarget) string {
	if req != nil && target != nil && req.Remote != "" && target.display != "" && req.Remote != target.display {
		text = strings.ReplaceAll(text, req.Remote, target.display)
	}
	text = syncURLCredentialsRE.ReplaceAllString(text, "${1}")
	if req != nil {
		for key, value := range req.Auth {
			lower := strings.ToLower(key)
			if len(value) < 4 {
				continue
			}
			if strings.Contains(lower, "secret") || strings.Contains(lower, "password") ||
				strings.Contains(lower, "token") || lower == "pass" {
				text = strings.ReplaceAll(text, value, "***")
			}
		}
	}
	return text
}

func truncateTail(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit > 0 && len(text) > limit {
		text = text[len(text)-limit:]
	}
	return text
}

func parseSyncTool(raw string) (string, error) {
	tool := strings.ToLower(strings.TrimSpace(raw))
	if tool == "" {
		return "auto", nil
	}
	switch tool {
	case "auto", "rsync", "rclone":
		return tool, nil
	}
	return "", apiErr(http.StatusBadRequest,
		"unsupported sync tool %q (supported: auto, rsync, rclone)", raw)
}

func parseSyncDirection(raw string) (string, error) {
	direction := strings.ToLower(strings.TrimSpace(raw))
	if direction == "" {
		return "push", nil
	}
	switch direction {
	case "push", "pull":
		return direction, nil
	}
	return "", apiErr(http.StatusBadRequest,
		"'direction' must be \"push\" or \"pull\", got %q", raw)
}

func cleanSyncAuth(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > 24 {
		return nil, apiErr(http.StatusBadRequest, "'auth' has too many entries (max 24)")
	}
	clean := make(map[string]string, len(raw))
	for key, value := range raw {
		if key == "" || len(key) > 64 || strings.ContainsAny(key, "\r\n\x00") {
			return nil, apiErr(http.StatusBadRequest, "'auth' keys must be non-empty printable strings")
		}
		if len(value) > maxSyncRemoteLen || strings.ContainsAny(value, "\r\n\x00") {
			return nil, apiErr(http.StatusBadRequest, "'auth[%s]' must be a single-line string", key)
		}
		clean[key] = value
	}
	return clean, nil
}

func validateAuthKeys(auth map[string]string, allowed ...string) error {
	if len(auth) == 0 {
		return nil
	}
	ok := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		ok[key] = true
	}
	var bad []string
	for key := range auth {
		if !ok[key] {
			bad = append(bad, key)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return apiErr(http.StatusBadRequest, "unsupported auth field(s) for this remote: %s",
			strings.Join(bad, ", "))
	}
	return nil
}

func parseSyncBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("must be true/false or 1/0")
}

func (s *Server) resolveSyncOptionFile(raw, label string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", apiErr(http.StatusBadRequest, "%s path must be non-empty", label)
	}
	path := expandHome(strings.TrimSpace(raw))
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.cfg.Workdir, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", apiErr(http.StatusBadRequest, "invalid %s path: %v", label, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", apiErr(http.StatusBadRequest, "%s not found: %s", label, abs)
		}
		return "", apiErr(http.StatusBadRequest, "cannot stat %s %s: %v", label, abs, err)
	}
	if !fi.Mode().IsRegular() {
		return "", apiErr(http.StatusBadRequest, "%s is not a regular file: %s", label, abs)
	}
	return abs, nil
}

func (s *Server) rcloneConfigPath(req *syncRequest) (string, error) {
	if strings.TrimSpace(req.Config) != "" {
		return s.resolveSyncOptionFile(req.Config, "rclone config")
	}
	if strings.TrimSpace(s.cfg.SyncRcloneConfig) != "" {
		return s.resolveSyncOptionFile(s.cfg.SyncRcloneConfig, "rclone config")
	}
	return "", nil
}

func writeTempRcloneConfig(fields [][2]string) (string, error) {
	f, err := os.CreateTemp("", "wbsync-rclone-*.conf")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	var b strings.Builder
	b.WriteString(syncRcloneConfigHeader)
	for _, field := range fields {
		b.WriteString(field[0])
		b.WriteString(" = ")
		b.WriteString(field[1])
		b.WriteString("\n")
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func (s *Server) resolveLocalSyncPath(raw string) (string, error) {
	path := expandHome(raw)
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.cfg.Workdir, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", apiErr(http.StatusBadRequest, "invalid local remote path: %v", err)
	}
	return abs, nil
}

func looksLikeLocalSyncPath(raw string) bool {
	switch raw {
	case ".", "..", "~":
		return true
	}
	return filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "./") ||
		strings.HasPrefix(raw, "../") || strings.HasPrefix(raw, "~/")
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return pathWithin(a, b) || pathWithin(b, a)
}

func quoteRsyncRshArg(value string) string {
	if value == "" {
		return "''"
	}
	plain := true
	for _, r := range value {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') &&
			!(r >= '0' && r <= '9') && !strings.ContainsRune("_./@:+-", r) {
			plain = false
			break
		}
	}
	if plain {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func buildRsyncRsh(key string, port int) string {
	parts := []string{"ssh", "-o", "BatchMode=yes"}
	if key != "" {
		parts = append(parts, "-i", quoteRsyncRshArg(key))
	}
	if port > 0 {
		parts = append(parts, "-p", strconv.Itoa(port))
	}
	return strings.Join(parts, " ")
}

func splitSCPRemote(raw string) (prefix, path string, ok bool) {
	if idx := strings.Index(raw, "]:"); idx >= 0 && strings.Contains(raw[:idx], "[") {
		return raw[:idx+1], raw[idx+2:], true
	}
	i := strings.Index(raw, ":")
	if i <= 0 || (i+1 < len(raw) && raw[i+1] == ':') {
		return "", "", false
	}
	return raw[:i], raw[i+1:], true
}

func (s *Server) makeLocalSyncTarget(toolPref, raw string, req *syncRequest, auth map[string]string) (*syncTarget, error) {
	if len(auth) > 0 {
		return nil, apiErr(http.StatusBadRequest, "'auth' is not supported for a local remote path")
	}
	if strings.TrimSpace(req.Config) != "" {
		return nil, apiErr(http.StatusBadRequest, "'config' is not supported for a local remote path")
	}
	if strings.TrimSpace(req.SSHKey) != "" || req.SSHPort != 0 {
		return nil, apiErr(http.StatusBadRequest, "'ssh_key'/'ssh_port' are not supported for a local remote path")
	}
	path, err := s.resolveLocalSyncPath(raw)
	if err != nil {
		return nil, err
	}
	if isFilesystemRoot(path) {
		return nil, apiErr(http.StatusBadRequest, "refusing to sync with filesystem root: %s", path)
	}
	tool := "rsync"
	if toolPref == "rclone" {
		tool = "rclone"
	}
	return &syncTarget{tool: tool, remote: path, display: path, localPath: path}, nil
}

func (s *Server) makeSSHRsyncTarget(remoteArg, display string, req *syncRequest, auth map[string]string, port int) (*syncTarget, error) {
	if len(auth) > 0 {
		return nil, apiErr(http.StatusBadRequest,
			"'auth' is not supported for rsync over ssh; use ssh_key/ssh_port or ssh-agent")
	}
	if strings.TrimSpace(req.Config) != "" {
		return nil, apiErr(http.StatusBadRequest, "'config' is not supported for rsync")
	}
	var key string
	if strings.TrimSpace(req.SSHKey) != "" {
		resolved, err := s.resolveSyncOptionFile(req.SSHKey, "ssh_key")
		if err != nil {
			return nil, err
		}
		key = resolved
	}
	if req.SSHPort > 0 {
		port = req.SSHPort
	}
	return &syncTarget{
		tool:    "rsync",
		remote:  remoteArg,
		display: display,
		rsh:     buildRsyncRsh(key, port),
	}, nil
}

func (s *Server) makeRcloneTarget(remoteArg, display string, req *syncRequest, auth map[string]string, configPath, tempConfig string) (*syncTarget, error) {
	if len(auth) > 0 {
		return nil, apiErr(http.StatusBadRequest,
			"'auth' is only supported for scheme remotes (s3://, gs://, sftp://) or rsync passwords")
	}
	if strings.TrimSpace(req.SSHKey) != "" || req.SSHPort != 0 {
		return nil, apiErr(http.StatusBadRequest,
			"'ssh_key'/'ssh_port' are only supported for ssh://, user@host:path or sftp:// remotes")
	}
	return &syncTarget{
		tool:       "rclone",
		remote:     remoteArg,
		display:    display,
		configPath: configPath,
		tempConfig: tempConfig,
	}, nil
}

func (s *Server) prepareSyncTarget(req *syncRequest) (*syncTarget, error) {
	raw := strings.TrimSpace(req.Remote)
	if raw == "" {
		return nil, apiErr(http.StatusBadRequest, "'remote' must be a non-empty string")
	}
	if len(raw) > maxSyncRemoteLen {
		return nil, apiErr(http.StatusBadRequest, "'remote' is too long (max %d bytes)", maxSyncRemoteLen)
	}
	if strings.ContainsAny(raw, "\r\n\x00") {
		return nil, apiErr(http.StatusBadRequest, "'remote' must not contain NUL or newline characters")
	}
	if strings.HasPrefix(raw, "-") {
		return nil, apiErr(http.StatusBadRequest, "'remote' must not start with '-'")
	}
	toolPref, err := parseSyncTool(req.Tool)
	if err != nil {
		return nil, err
	}
	if req.SSHPort < 0 || req.SSHPort > 65535 {
		return nil, apiErr(http.StatusBadRequest, "'ssh_port' must be between 1 and 65535")
	}
	auth, err := cleanSyncAuth(req.Auth)
	if err != nil {
		return nil, err
	}

	if strings.Contains(raw, "://") {
		u, parseErr := url.Parse(raw)
		if parseErr != nil || u.Scheme == "" {
			return nil, apiErr(http.StatusBadRequest, "invalid 'remote' URL: %v", parseErr)
		}
		scheme := strings.ToLower(u.Scheme)
		display := redactSyncRemote(raw)
		switch scheme {
		case "file":
			if u.Host != "" && u.Host != "localhost" {
				return nil, apiErr(http.StatusBadRequest, "file:// remote must not include a host: %s", display)
			}
			if u.User != nil {
				return nil, apiErr(http.StatusBadRequest, "file:// remote must not include credentials")
			}
			if u.Path == "" {
				return nil, apiErr(http.StatusBadRequest, "file:// remote must include a path")
			}
			return s.makeLocalSyncTarget(toolPref, filepath.FromSlash(u.Path), req, auth)

		case "rsync":
			if toolPref == "rclone" {
				return nil, apiErr(http.StatusBadRequest, "remote scheme rsync:// requires tool \"rsync\"")
			}
			if strings.TrimSpace(req.Config) != "" {
				return nil, apiErr(http.StatusBadRequest, "'config' is not supported for rsync")
			}
			if strings.TrimSpace(req.SSHKey) != "" || req.SSHPort != 0 {
				return nil, apiErr(http.StatusBadRequest, "'ssh_key'/'ssh_port' are not supported for rsync:// remotes")
			}
			if err := validateAuthKeys(auth, "user", "password"); err != nil {
				return nil, err
			}
			if u.User != nil {
				if _, hasPass := u.User.Password(); hasPass {
					return nil, apiErr(http.StatusBadRequest,
						"rsync:// remote must not embed a password; use auth.password instead")
				}
			}
			remoteArg := raw
			if user := strings.TrimSpace(auth["user"]); user != "" {
				u.User = url.User(user)
				remoteArg = u.String()
			}
			env := map[string]string{}
			if password, ok := auth["password"]; ok && password != "" {
				env["RSYNC_PASSWORD"] = password
			}
			return &syncTarget{
				tool:    "rsync",
				remote:  remoteArg,
				display: redactSyncRemote(remoteArg),
				env:     env,
			}, nil

		case "ssh", "scp":
			if toolPref == "rclone" {
				return nil, apiErr(http.StatusBadRequest, "remote scheme %s:// requires tool \"rsync\"", scheme)
			}
			if u.User != nil {
				if _, hasPass := u.User.Password(); hasPass {
					return nil, apiErr(http.StatusBadRequest,
						"%s:// remote must not embed a password; use ssh_key/ssh-agent", scheme)
				}
			}
			host := u.Hostname()
			if host == "" {
				return nil, apiErr(http.StatusBadRequest, "%s:// remote must include a host", scheme)
			}
			port := 0
			if rawPort := u.Port(); rawPort != "" {
				parsed, portErr := strconv.Atoi(rawPort)
				if portErr != nil || parsed <= 0 || parsed > 65535 {
					return nil, apiErr(http.StatusBadRequest, "invalid ssh port %q", rawPort)
				}
				port = parsed
			}
			path := u.Path
			if path == "" {
				path = "/"
			} else if strings.HasPrefix(path, "/~/") {
				path = "~/" + path[3:]
			}
			hostArg := host
			if strings.Contains(host, ":") {
				hostArg = "[" + host + "]"
			}
			userPrefix := ""
			if u.User != nil && u.User.Username() != "" {
				userPrefix = u.User.Username() + "@"
			}
			return s.makeSSHRsyncTarget(userPrefix+hostArg+":"+path, display, req, auth, port)

		case "s3", "gs", "sftp":
			if toolPref == "rsync" {
				return nil, apiErr(http.StatusBadRequest,
					"remote scheme %s:// requires tool \"rclone\"", scheme)
			}
			if strings.TrimSpace(req.Config) != "" {
				return nil, apiErr(http.StatusBadRequest,
					"'config' cannot be combined with a %s:// URL remote (credentials are adapted automatically)", scheme)
			}
			target, err := s.buildRcloneSchemeTarget(scheme, u, raw, display, req, auth)
			if err != nil {
				return nil, err
			}
			return target, nil

		default:
			return nil, apiErr(http.StatusBadRequest,
				"unsupported remote URL scheme %q (supported: rsync://, ssh://, file://, s3://, gs://, sftp://)", scheme)
		}
	}

	if looksLikeLocalSyncPath(raw) {
		return s.makeLocalSyncTarget(toolPref, raw, req, auth)
	}

	// rsync daemon syntax: host::module or user@host::module.
	if strings.Contains(raw, "::") && !strings.HasPrefix(raw, "[") && !strings.Contains(raw, "]:") {
		if toolPref == "rclone" {
			return nil, apiErr(http.StatusBadRequest, "rsync daemon remote requires tool \"rsync\"")
		}
		if strings.TrimSpace(req.Config) != "" {
			return nil, apiErr(http.StatusBadRequest, "'config' is not supported for rsync")
		}
		if strings.TrimSpace(req.SSHKey) != "" || req.SSHPort != 0 {
			return nil, apiErr(http.StatusBadRequest, "'ssh_key'/'ssh_port' are not supported for rsync daemon remotes")
		}
		if err := validateAuthKeys(auth, "password"); err != nil {
			return nil, err
		}
		env := map[string]string{}
		if password, ok := auth["password"]; ok && password != "" {
			env["RSYNC_PASSWORD"] = password
		}
		return &syncTarget{tool: "rsync", remote: raw, display: redactSyncRemote(raw), env: env}, nil
	}

	prefix, remotePath, hasSCP := splitSCPRemote(raw)
	if hasSCP {
		looksSSH := strings.Contains(prefix, "@") || strings.Contains(prefix, ".") || prefix == "localhost"
		if toolPref == "rsync" || (toolPref == "auto" && looksSSH) {
			if strings.ContainsAny(prefix, "/ \t") || prefix == "" {
				return nil, apiErr(http.StatusBadRequest, "invalid ssh remote %q", redactSyncRemote(raw))
			}
			if remotePath == "" {
				return nil, apiErr(http.StatusBadRequest, "ssh remote path must be non-empty")
			}
			return s.makeSSHRsyncTarget(raw, redactSyncRemote(raw), req, auth, 0)
		}
		return s.makeRcloneConfiguredTarget(raw, req, auth)
	}

	// No colon and not matched above: treat as a local path.
	return s.makeLocalSyncTarget(toolPref, raw, req, auth)
}

func (s *Server) makeRcloneConfiguredTarget(raw string, req *syncRequest, auth map[string]string) (*syncTarget, error) {
	configPath, err := s.rcloneConfigPath(req)
	if err != nil {
		return nil, err
	}
	return s.makeRcloneTarget(raw, redactSyncRemote(raw), req, auth, configPath, "")
}

func (s *Server) buildRcloneSchemeTarget(scheme string, u *url.URL, raw, display string, req *syncRequest, auth map[string]string) (*syncTarget, error) {
	if req.Tool != "" && strings.ToLower(strings.TrimSpace(req.Tool)) == "rsync" {
		return nil, apiErr(http.StatusBadRequest, "remote scheme %s:// requires tool \"rclone\"", scheme)
	}
	switch scheme {
	case "s3":
		if u.User != nil {
			return nil, apiErr(http.StatusBadRequest, "s3:// remote must not include credentials in the URL; use auth fields")
		}
		if err := validateAuthKeys(auth, "access_key_id", "secret_access_key", "session_token",
			"region", "endpoint", "provider", "env_auth"); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.SSHKey) != "" || req.SSHPort != 0 {
			return nil, apiErr(http.StatusBadRequest, "'ssh_key'/'ssh_port' are not supported for s3:// remotes")
		}
		bucket := u.Host
		if bucket == "" {
			return nil, apiErr(http.StatusBadRequest, "s3:// remote must include a bucket name")
		}
		fields := [][2]string{{"type", "s3"}}
		provider := auth["provider"]
		if provider == "" {
			if auth["endpoint"] != "" {
				provider = "Other"
			} else {
				provider = "AWS"
			}
		}
		fields = append(fields, [2]string{"provider", provider})
		hasCreds := auth["access_key_id"] != "" || auth["secret_access_key"] != ""
		envAuth := !hasCreds
		if rawEnvAuth := strings.TrimSpace(auth["env_auth"]); rawEnvAuth != "" {
			parsed, err := parseSyncBool(rawEnvAuth)
			if err != nil {
				return nil, apiErr(http.StatusBadRequest, "auth.env_auth %v", err)
			}
			envAuth = parsed
		}
		fields = append(fields, [2]string{"env_auth", strconv.FormatBool(envAuth)})
		for _, key := range []string{"access_key_id", "secret_access_key", "session_token", "region", "endpoint"} {
			if value := auth[key]; value != "" {
				fields = append(fields, [2]string{key, value})
			}
		}
		tempConfig, err := writeTempRcloneConfig(fields)
		if err != nil {
			return nil, apiErr(http.StatusInternalServerError, "cannot write temporary rclone config: %v", err)
		}
		remoteArg := syncRcloneRemoteName + ":" + bucket
		if prefix := strings.TrimLeft(u.Path, "/"); prefix != "" {
			remoteArg += "/" + prefix
		}
		return s.makeRcloneTarget(remoteArg, display, req, nil, "", tempConfig)

	case "gs":
		if u.User != nil {
			return nil, apiErr(http.StatusBadRequest, "gs:// remote must not include credentials in the URL; use auth fields")
		}
		if err := validateAuthKeys(auth, "service_account_file", "key_file", "env_auth", "project_number"); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.SSHKey) != "" || req.SSHPort != 0 {
			return nil, apiErr(http.StatusBadRequest, "'ssh_key'/'ssh_port' are not supported for gs:// remotes")
		}
		bucket := u.Host
		if bucket == "" {
			return nil, apiErr(http.StatusBadRequest, "gs:// remote must include a bucket name")
		}
		fields := [][2]string{{"type", "google cloud storage"}}
		keyFile := auth["service_account_file"]
		if keyFile == "" {
			keyFile = auth["key_file"]
		}
		if keyFile != "" {
			resolved, err := s.resolveSyncOptionFile(keyFile, "service_account_file")
			if err != nil {
				return nil, err
			}
			fields = append(fields, [2]string{"service_account_file", resolved})
		}
		envAuth := keyFile == ""
		if rawEnvAuth := strings.TrimSpace(auth["env_auth"]); rawEnvAuth != "" {
			parsed, err := parseSyncBool(rawEnvAuth)
			if err != nil {
				return nil, apiErr(http.StatusBadRequest, "auth.env_auth %v", err)
			}
			envAuth = parsed
		}
		fields = append(fields, [2]string{"env_auth", strconv.FormatBool(envAuth)})
		if project := auth["project_number"]; project != "" {
			fields = append(fields, [2]string{"project_number", project})
		}
		tempConfig, err := writeTempRcloneConfig(fields)
		if err != nil {
			return nil, apiErr(http.StatusInternalServerError, "cannot write temporary rclone config: %v", err)
		}
		remoteArg := syncRcloneRemoteName + ":" + bucket
		if prefix := strings.TrimLeft(u.Path, "/"); prefix != "" {
			remoteArg += "/" + prefix
		}
		return s.makeRcloneTarget(remoteArg, display, req, nil, "", tempConfig)

	case "sftp":
		if u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				return nil, apiErr(http.StatusBadRequest,
					"sftp:// remote must not embed a password; use ssh_key/ssh-agent")
			}
		}
		if err := validateAuthKeys(auth, "key_file", "use_agent", "user"); err != nil {
			return nil, err
		}
		host := u.Hostname()
		if host == "" {
			return nil, apiErr(http.StatusBadRequest, "sftp:// remote must include a host")
		}
		port := req.SSHPort
		if port == 0 {
			if rawPort := u.Port(); rawPort != "" {
				parsed, portErr := strconv.Atoi(rawPort)
				if portErr != nil || parsed <= 0 || parsed > 65535 {
					return nil, apiErr(http.StatusBadRequest, "invalid ssh port %q", rawPort)
				}
				port = parsed
			}
		}
		if port == 0 {
			port = 22
		}
		user := auth["user"]
		if u.User != nil && u.User.Username() != "" {
			user = u.User.Username()
		}
		if user == "" {
			return nil, apiErr(http.StatusBadRequest, "sftp:// remote must include a user (user@host or auth.user)")
		}
		keyFile := auth["key_file"]
		if keyFile == "" {
			keyFile = req.SSHKey
		}
		if keyFile != "" {
			resolved, err := s.resolveSyncOptionFile(keyFile, "key_file")
			if err != nil {
				return nil, err
			}
			keyFile = resolved
		}
		useAgent := true
		if rawUseAgent := strings.TrimSpace(auth["use_agent"]); rawUseAgent != "" {
			parsed, err := parseSyncBool(rawUseAgent)
			if err != nil {
				return nil, apiErr(http.StatusBadRequest, "auth.use_agent %v", err)
			}
			useAgent = parsed
		} else if keyFile != "" {
			useAgent = false
		}
		fields := [][2]string{
			{"type", "sftp"},
			{"host", host},
			{"user", user},
			{"port", strconv.Itoa(port)},
			{"use_agent", strconv.FormatBool(useAgent)},
		}
		if keyFile != "" {
			fields = append(fields, [2]string{"key_file", keyFile})
		}
		tempConfig, err := writeTempRcloneConfig(fields)
		if err != nil {
			return nil, apiErr(http.StatusInternalServerError, "cannot write temporary rclone config: %v", err)
		}
		remoteArg := syncRcloneRemoteName + ":" + u.Path
		cleanReq := *req
		cleanReq.SSHKey = ""
		cleanReq.SSHPort = 0
		return s.makeRcloneTarget(remoteArg, display, &cleanReq, nil, "", tempConfig)
	}
	return nil, apiErr(http.StatusBadRequest, "unsupported rclone remote scheme %q", scheme)
}

func requireSyncTool(tool string) (string, error) {
	path, err := lookPath(tool)
	if err != nil || path == "" {
		if tool == "rsync" {
			return "", apiErr(http.StatusNotImplemented,
				"rsync is not installed; install the rsync package or use tool \"rclone\"")
		}
		return "", apiErr(http.StatusNotImplemented,
			"rclone is not installed; install rclone or use tool \"rsync\"")
	}
	return path, nil
}

func withTrailingSlash(path string) string {
	if strings.HasSuffix(path, "/") {
		return path
	}
	return path + "/"
}

func buildRsyncArgs(target *syncTarget, src, dst string, req *syncRequest, direction string, staged, dryRun bool) []string {
	args := []string{"-a", "--itemize-changes", "--stats", "--protect-args"}
	if dryRun {
		args = append(args, "--dry-run")
	}
	if !staged && direction == "push" {
		if !dryRun {
			args = append(args, "--delay-updates")
		}
		if req.Delete {
			if dryRun {
				args = append(args, "--delete")
			} else {
				args = append(args, "--delete-delay")
			}
		}
	}
	if dryRun && direction == "pull" && req.Delete {
		args = append(args, "--delete")
	}
	for _, pattern := range req.Exclude {
		args = append(args, "--exclude="+pattern)
	}
	if target.rsh != "" {
		args = append(args, "--rsh="+target.rsh)
	}
	args = append(args, withTrailingSlash(src), withTrailingSlash(dst))
	return args
}

func buildRcloneArgs(target *syncTarget, src, dst string, req *syncRequest, direction string, staged, dryRun bool) []string {
	args := make([]string, 0, 16)
	if target.configPath != "" {
		args = append(args, "--config", target.configPath)
	}
	args = append(args, "-v", "--stats-one-line")
	if dryRun {
		args = append(args, "--dry-run")
	}
	for _, pattern := range req.Exclude {
		args = append(args, "--exclude", pattern)
	}
	action := "copy"
	if req.Delete && !staged && (direction == "push" || dryRun) {
		action = "sync"
	}
	args = append(args, action, src, dst)
	return args
}

func copyFileWithMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		targetPath := dst
		if rel != "." {
			targetPath = filepath.Join(dst, rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, targetPath)
		case d.IsDir():
			if rel == "." {
				return nil
			}
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
			return os.Chmod(targetPath, info.Mode().Perm())
		case info.Mode().IsRegular():
			return copyFileWithMode(p, targetPath, info.Mode().Perm())
		default:
			return fmt.Errorf("unsupported file type in destination: %s", p)
		}
	})
}

func swapDir(stage, target string) error {
	parent := filepath.Dir(target)
	backup := ""
	if _, err := os.Lstat(target); err == nil {
		tmp, err := os.MkdirTemp(parent, ".wbsync-old-*")
		if err != nil {
			return err
		}
		backup = tmp
		if err := os.Remove(backup); err != nil {
			return err
		}
		if err := os.Rename(target, backup); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(stage, target); err != nil {
		if backup != "" {
			_ = os.Rename(backup, target)
		}
		return err
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return nil
}

var (
	rsyncNumberFilesRE      = regexp.MustCompile(`Number of files:\s+([\d,]+)`)
	rsyncNumberCreatedRE    = regexp.MustCompile(`Number of created files:\s+([\d,]+)`)
	rsyncNumberDeletedRE    = regexp.MustCompile(`Number of deleted files:\s+([\d,]+)`)
	rsyncTransferredFilesRE = regexp.MustCompile(`Number of regular files transferred:\s+([\d,]+)`)
	rsyncTotalSizeRE        = regexp.MustCompile(`Total file size:\s+([\d,]+)\s+bytes`)
	rsyncTransferredSizeRE  = regexp.MustCompile(`Total transferred file size:\s+([\d,]+)\s+bytes`)
	rsyncLiteralDataRE      = regexp.MustCompile(`Literal data:\s+([\d,]+)\s+bytes`)
	rsyncTotalSizeSpeedupRE = regexp.MustCompile(`total size is\s+([\d,]+)\s+speedup is\s+([0-9.]+)`)
	rcloneDeletedFilesRE    = regexp.MustCompile(`Deleted:\s+(\d+)\s+\(files\)`)
	rcloneChecksRE          = regexp.MustCompile(`Checks:\s+(\d+)\s*/\s*(\d+)`)
	rcloneStatsAmountRE     = regexp.MustCompile(`^\s*([0-9.]+)\s*([KMGTPE]?i?B)?\s*/\s*([0-9.]+)\s*([KMGTPE]?i?B)?`)
)

func parseCommaInt(raw string) int64 {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), ",", "")
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return value
}

func parseRsyncSummary(text string) syncSummary {
	var summary syncSummary
	if m := rsyncNumberFilesRE.FindStringSubmatch(text); m != nil {
		summary.Files = int(parseCommaInt(m[1]))
	}
	if m := rsyncNumberCreatedRE.FindStringSubmatch(text); m != nil {
		summary.Created = int(parseCommaInt(m[1]))
	}
	if m := rsyncNumberDeletedRE.FindStringSubmatch(text); m != nil {
		summary.Deleted = int(parseCommaInt(m[1]))
	}
	if m := rsyncTransferredFilesRE.FindStringSubmatch(text); m != nil {
		summary.TransferredFiles = int(parseCommaInt(m[1]))
	}
	if m := rsyncTotalSizeRE.FindStringSubmatch(text); m != nil {
		summary.TotalBytes = parseCommaInt(m[1])
	}
	if m := rsyncTransferredSizeRE.FindStringSubmatch(text); m != nil {
		summary.TransferredBytes = parseCommaInt(m[1])
	}
	if m := rsyncLiteralDataRE.FindStringSubmatch(text); m != nil {
		summary.LiteralBytes = parseCommaInt(m[1])
	}
	if m := rsyncTotalSizeSpeedupRE.FindStringSubmatch(text); m != nil {
		if summary.TotalBytes == 0 {
			summary.TotalBytes = parseCommaInt(m[1])
		}
		if speedup, err := strconv.ParseFloat(strings.ReplaceAll(m[2], ",", "."), 64); err == nil {
			summary.Speedup = speedup
		}
	}
	return summary
}

func parseHumanSyncBytes(value, unit string) int64 {
	number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return 0
	}
	multiplier := float64(1)
	switch strings.ToUpper(strings.TrimSpace(unit)) {
	case "", "B":
		multiplier = 1
	case "KB", "KIB":
		multiplier = 1024
	case "MB", "MIB":
		multiplier = 1024 * 1024
	case "GB", "GIB":
		multiplier = 1024 * 1024 * 1024
	case "TB", "TIB":
		multiplier = 1024 * 1024 * 1024 * 1024
	case "PB", "PIB":
		multiplier = 1024 * 1024 * 1024 * 1024 * 1024
	}
	return int64(number * multiplier)
}

func parseRcloneSummary(text string) syncSummary {
	var summary syncSummary
	for _, line := range strings.Split(text, "\n") {
		idx := strings.Index(line, "Transferred:")
		if idx >= 0 {
			rest := strings.TrimSpace(line[idx+len("Transferred:"):])
			if m := rcloneStatsAmountRE.FindStringSubmatch(rest); m != nil {
				if m[2] != "" || m[4] != "" {
					summary.TransferredBytes = parseHumanSyncBytes(m[1], m[2])
					summary.TotalBytes = parseHumanSyncBytes(m[3], m[4])
				} else {
					transferred, _ := strconv.Atoi(m[1])
					total, _ := strconv.Atoi(m[3])
					summary.TransferredFiles = transferred
					if total > 0 {
						summary.Files = total
					}
				}
			}
		}
		if m := rcloneDeletedFilesRE.FindStringSubmatch(line); m != nil {
			deleted, _ := strconv.Atoi(m[1])
			summary.Deleted = deleted
		}
		if m := rcloneChecksRE.FindStringSubmatch(line); m != nil {
			checked, _ := strconv.Atoi(m[2])
			summary.Checks = checked
		}
	}
	return summary
}

// handleSync mirrors a single project directory between the sandbox and a
// remote address using rsync or rclone. Remotes whose destination is a local
// filesystem path (and every pull) are staged in a sibling directory and
// swapped into place only after a successful transfer, so failures never
// leave a half-written destination behind.
func (s *Server) handleSync(r *http.Request) (any, error) {
	if err := s.checkToken(r); err != nil {
		return nil, err
	}
	raw, err := s.readBody(r)
	if err != nil {
		return nil, err
	}
	var req syncRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, apiErr(http.StatusBadRequest, "invalid JSON: %v", err)
	}
	direction, err := parseSyncDirection(req.Direction)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Path) == "" {
		return nil, apiErr(http.StatusBadRequest, "'path' must be a non-empty string")
	}
	projectPath, err := s.resolvePath(req.Path)
	if err != nil {
		var ae *ApiError
		if asApiError(err, &ae) {
			return nil, apiErr(http.StatusBadRequest, "'path' is invalid: %s", ae.Message)
		}
		return nil, apiErr(http.StatusBadRequest, "'path' is invalid: %v", err)
	}
	if isFilesystemRoot(projectPath) {
		return nil, apiErr(http.StatusBadRequest, "refusing to sync filesystem root: %s", projectPath)
	}
	if len(req.Exclude) > maxSyncExcludes {
		return nil, apiErr(http.StatusBadRequest, "'exclude' has too many entries (max %d)", maxSyncExcludes)
	}
	for i, pattern := range req.Exclude {
		if pattern == "" || len(pattern) > 1024 || strings.ContainsAny(pattern, "\r\n\x00") {
			return nil, apiErr(http.StatusBadRequest,
				"'exclude[%d]' must be a non-empty single-line pattern (max 1024 bytes)", i)
		}
	}

	target, err := s.prepareSyncTarget(&req)
	if err != nil {
		return nil, err
	}
	defer target.cleanup()

	if direction == "push" {
		fi, statErr := os.Stat(projectPath)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				return nil, apiErr(http.StatusNotFound, "project path not found: %s", projectPath)
			}
			return nil, apiErr(http.StatusBadRequest, "cannot stat project path: %v", statErr)
		}
		if !fi.IsDir() {
			return nil, apiErr(http.StatusBadRequest, "'path' must be an existing directory for push: %s", projectPath)
		}
	} else {
		if fi, statErr := os.Lstat(projectPath); statErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return nil, apiErr(http.StatusBadRequest,
					"pull target must be a directory (not a file or symlink): %s", projectPath)
			}
		} else if !os.IsNotExist(statErr) {
			return nil, apiErr(http.StatusBadRequest, "cannot stat pull target: %v", statErr)
		}
	}

	if target.localPath != "" {
		if pathsOverlap(projectPath, target.localPath) {
			return nil, apiErr(http.StatusBadRequest,
				"local remote path must not overlap the project path: %s", target.localPath)
		}
		if direction == "pull" {
			fi, statErr := os.Stat(target.localPath)
			if statErr != nil {
				if os.IsNotExist(statErr) {
					return nil, apiErr(http.StatusNotFound, "remote local path not found: %s", target.localPath)
				}
				return nil, apiErr(http.StatusBadRequest, "cannot stat remote local path: %v", statErr)
			}
			if !fi.IsDir() {
				return nil, apiErr(http.StatusBadRequest, "remote local path must be a directory: %s", target.localPath)
			}
		} else if fi, statErr := os.Lstat(target.localPath); statErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return nil, apiErr(http.StatusBadRequest,
					"local remote destination must be a directory (not a file or symlink): %s", target.localPath)
			}
		} else if !os.IsNotExist(statErr) {
			return nil, apiErr(http.StatusBadRequest, "cannot stat local remote destination: %v", statErr)
		}
	}

	toolPath, err := requireSyncTool(target.tool)
	if err != nil {
		return nil, err
	}

	timeout := s.cfg.SyncTimeout
	if timeout <= 0 {
		timeout = defaultSyncTimeout
	}

	stageDir := ""
	swapTarget := ""
	oldMode := os.FileMode(0)
	targetExists := false
	if !req.DryRun {
		if direction == "pull" {
			swapTarget = projectPath
		} else if target.localPath != "" {
			swapTarget = target.localPath
		}
	}
	if swapTarget != "" {
		parent := filepath.Dir(swapTarget)
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return nil, apiErr(http.StatusBadRequest, "cannot create destination parent directory: %v", err)
		}
		if fi, statErr := os.Lstat(swapTarget); statErr == nil {
			oldMode = fi.Mode().Perm()
			targetExists = true
		}
		stage, mkErr := os.MkdirTemp(parent, ".wbsync-stage-*")
		if mkErr != nil {
			return nil, apiErr(http.StatusInternalServerError, "cannot create staging directory: %v", mkErr)
		}
		stageDir = stage
		defer func() {
			if stageDir != "" {
				_ = os.RemoveAll(stageDir)
			}
		}()
		if err := os.Chmod(stageDir, 0o755); err != nil {
			return nil, apiErr(http.StatusInternalServerError, "cannot prepare staging directory: %v", err)
		}
		if !req.Delete && targetExists {
			if err := copyTree(swapTarget, stageDir); err != nil {
				return nil, apiErr(http.StatusInternalServerError,
					"cannot seed staging directory from destination: %v", err)
			}
		}
	}

	var src, dst string
	staged := stageDir != ""
	if direction == "push" {
		src = projectPath
		if staged {
			dst = stageDir
		} else {
			dst = target.remote
		}
	} else {
		src = target.remote
		if staged {
			dst = stageDir
		} else {
			dst = projectPath
		}
	}

	var args []string
	if target.tool == "rsync" {
		args = buildRsyncArgs(target, src, dst, &req, direction, staged, req.DryRun)
	} else {
		args = buildRcloneArgs(target, src, dst, &req, direction, staged, req.DryRun)
	}

	started := time.Now()
	stdout := &tailBuffer{max: syncTailBytes}
	stderr := &tailBuffer{max: syncTailBytes}
	cmd := exec.Command(toolPath, args...)
	cmd.Env = mergeEnv(target.env)
	cmd.Stdin = nil
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, apiErr(http.StatusInternalServerError, "failed to start %s: %v", target.tool, err)
	}
	outcome := waitCommand(cmd, timeout, r.Context().Done())
	if outcome.Cancelled {
		return nil, apiErr(http.StatusRequestTimeout, "sync cancelled")
	}
	if outcome.TimedOut {
		return nil, apiErr(http.StatusGatewayTimeout, "sync timed out after %s", timeout)
	}
	if outcome.WaitErr != nil || outcome.ExitCode != 0 {
		detail := truncateTail(stderr.String(), syncErrorTailBytes)
		if detail == "" {
			detail = truncateTail(stdout.String(), syncErrorTailBytes)
		}
		if detail == "" {
			if outcome.WaitErr != nil {
				detail = outcome.WaitErr.Error()
			} else {
				detail = fmt.Sprintf("exit code %d", outcome.ExitCode)
			}
		}
		detail = redactSyncText(detail, &req, target)
		return nil, apiErr(http.StatusInternalServerError, "sync failed (exit %d): %s",
			outcome.ExitCode, detail)
	}

	if staged {
		if targetExists && oldMode != 0 {
			_ = os.Chmod(stageDir, oldMode)
		}
		if err := swapDir(stageDir, swapTarget); err != nil {
			return nil, apiErr(http.StatusInternalServerError,
				"cannot replace destination directory: %v", err)
		}
		stageDir = ""
	}

	combined := stdout.String() + "\n" + stderr.String()
	summary := syncSummary{}
	if target.tool == "rsync" {
		summary = parseRsyncSummary(combined)
	} else {
		summary = parseRcloneSummary(combined)
	}
	output := strings.TrimSpace(redactSyncText(combined, &req, target))
	if len(output) > syncOutputLimit {
		output = output[len(output)-syncOutputLimit:]
	}
	return syncResult{
		OK:         true,
		Tool:       target.tool,
		Direction:  direction,
		Path:       projectPath,
		Remote:     target.display,
		Delete:     req.Delete,
		DryRun:     req.DryRun,
		Summary:    summary,
		Output:     output,
		DurationMS: time.Since(started).Milliseconds(),
	}, nil
}
