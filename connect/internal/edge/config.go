package edge

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"strconv"
	"strings"
)

const (
	Service = "wb-connect-edge-helper"
	Version = "2.1.0"
)

// Hook defines one internal auth/secret endpoint consumed by nginx
// auth_request. Service-specific knowledge lives in the hooks JSON file, not
// in this binary.
type Hook struct {
	Type string `json:"type"` // "cookie-login" or "json-header"

	// cookie-login
	TokenFile      string `json:"token_file"`
	CookieHost     string `json:"cookie_host"`
	CookiePrefix   string `json:"cookie_prefix"`
	CookieName     string `json:"cookie_name"`
	LoginPath      string `json:"login_path"`
	TokenParam     string `json:"token_param"`
	LoginHeader    string `json:"login_header"`
	RedirectStatus int    `json:"redirect_status"`
	MissingStatus  int    `json:"missing_status"`

	// json-header
	SourceFile  string `json:"source_file"`
	JSONField   string `json:"json_field"`
	OverrideEnv string `json:"override_env"`
	Header      string `json:"header"`
	ValuePrefix string `json:"value_prefix"`
}

type hooksFile struct {
	Hooks map[string]Hook `json:"hooks"`
}

// Config holds all tunables for the internal auth_request helper.
type Config struct {
	Bind      string
	Port      int
	HooksFile string
	Hooks     map[string]Hook
}

// ListenAddr returns host:port for http.Server.
func (c Config) ListenAddr() string {
	return net.JoinHostPort(c.Bind, strconv.Itoa(c.Port))
}

// LoadConfig reads helper configuration from environment and the hooks file.
func LoadConfig() (Config, error) {
	cfg := Config{
		Bind:      envString("EDGE_BIND", "127.0.0.1"),
		Port:      envInt("EDGE_PORT", 3102),
		HooksFile: envString("EDGE_HOOKS_FILE", ""),
		Hooks:     map[string]Hook{},
	}
	if cfg.HooksFile == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(cfg.HooksFile)
	if err != nil {
		return cfg, err
	}
	var parsed hooksFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		return cfg, err
	}
	cfg.Hooks = make(map[string]Hook, len(parsed.Hooks))
	for path, hook := range parsed.Hooks {
		path = strings.TrimRight(strings.TrimSpace(path), "/")
		if path == "" {
			path = "/"
		}
		normalizeHook(&hook)
		cfg.Hooks[path] = hook
	}
	return cfg, nil
}

func normalizeHook(hook *Hook) {
	switch strings.ToLower(strings.TrimSpace(hook.Type)) {
	case "cookie-login":
		hook.Type = "cookie-login"
		if hook.TokenParam == "" {
			hook.TokenParam = "token"
		}
		if hook.LoginPath == "" {
			hook.LoginPath = "/"
		}
		if hook.LoginHeader == "" {
			hook.LoginHeader = "X-Login-Location"
		}
		if hook.RedirectStatus <= 0 {
			hook.RedirectStatus = 401
		}
		if hook.MissingStatus <= 0 {
			hook.MissingStatus = 503
		}
		if hook.CookiePrefix == "" {
			hook.CookiePrefix = "auth-"
		}
		if hook.CookieName == "" {
			hostSource := strings.TrimSpace(hook.CookieHost)
			if hostSource == "" {
				hostSource = envString("EDGE_PUBLIC_HOST", "")
			}
			if hostSource == "" {
				hostSource = envString("SANDBOX_HOST", "127.0.0.1")
			}
			hook.CookieHost = hostOnly(hostSource)
			sum := sha256.Sum256([]byte(hook.CookieHost))
			hook.CookieName = hook.CookiePrefix + base64.RawURLEncoding.EncodeToString(sum[:])
		} else {
			hook.CookieHost = hostOnly(hook.CookieHost)
		}
	case "json-header":
		hook.Type = "json-header"
		if hook.JSONField == "" {
			hook.JSONField = "api_key"
		}
		if hook.Header == "" {
			hook.Header = "X-Api-Key"
		}
	}
}

func envString(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return strings.TrimSpace(v)
	}
	return fallback
}

func envInt(name string, fallback int) int {
	v, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

// hostOnly returns a lower-case hostname without port or IPv6 brackets.
func hostOnly(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if strings.HasPrefix(value, "[") {
		if end := strings.IndexByte(value, ']'); end > 0 {
			return value[1:end]
		}
		return value
	}
	if strings.Count(value, ":") == 1 {
		if i := strings.IndexByte(value, ':'); i >= 0 {
			return value[:i]
		}
	}
	return value
}
