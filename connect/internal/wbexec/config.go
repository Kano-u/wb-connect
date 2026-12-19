package wbexec

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	Service         = "workbuddy-exec"
	Version         = "1.2.0"
	ProtocolVersion = 2
)

// Config holds all tunables for the standalone exec server. Values are loaded
// from WB_* environment variables so wbstack/systemd can configure it without
// flags or config files.
type Config struct {
	Bind              string
	Port              int
	Workdir           string
	Shell             string
	DefaultTimeout    time.Duration
	MaxTimeout        time.Duration
	MaxOutput         int64
	MaxBody           int64
	MaxUpload         int64
	Token             string
	JobsDir           string
	JobTimeout        time.Duration
	JobMaxTimeout     time.Duration
	MaxJobs           int
	JobRetention      int
	ArtifactRetention int
	PacksDir          string
	SnapshotTimeout   time.Duration
	SyncTimeout       time.Duration
	SyncRcloneConfig  string
}

// ListenAddr returns the host:port for http.Server.
func (c Config) ListenAddr() string {
	return netJoinHostPort(c.Bind, c.Port)
}

func LoadConfig() Config {
	cfg := Config{
		Bind:              envString("WB_BIND", "0.0.0.0"),
		Port:              envInt("WB_PORT", 3000),
		Workdir:           envString("WB_WORKDIR", ""),
		Shell:             envString("WB_SHELL", ""),
		DefaultTimeout:    time.Duration(envFloat("WB_TIMEOUT", 120) * float64(time.Second)),
		MaxTimeout:        time.Duration(envFloat("WB_MAX_TIMEOUT", 600) * float64(time.Second)),
		MaxOutput:         int64(envInt("WB_MAX_OUTPUT", 262144)),
		MaxBody:           int64(envInt("WB_MAX_BODY", 1024*1024)),
		MaxUpload:         int64(envInt("WB_MAX_UPLOAD", 64*1024*1024)),
		Token:             envString("WB_EXEC_TOKEN", ""),
		JobsDir:           envString("WB_JOBS_DIR", ""),
		JobTimeout:        time.Duration(envFloat("WB_JOB_TIMEOUT", 3600) * float64(time.Second)),
		JobMaxTimeout:     time.Duration(envFloat("WB_JOB_MAX_TIMEOUT", 86400) * float64(time.Second)),
		MaxJobs:           envInt("WB_MAX_JOBS", 4),
		JobRetention:      envInt("WB_JOB_RETENTION", 100),
		ArtifactRetention: envInt("WB_ARTIFACT_RETENTION", 20),
		PacksDir:          envString("WB_PACKS_DIR", ""),
		SnapshotTimeout:   time.Duration(envFloat("WB_SNAPSHOT_TIMEOUT", 600) * float64(time.Second)),
		SyncTimeout:       time.Duration(envFloat("WB_SYNC_TIMEOUT", 600) * float64(time.Second)),
		SyncRcloneConfig:  envString("WB_SYNC_RCLONE_CONFIG", ""),
	}
	if cfg.Workdir == "" {
		if fi, err := os.Stat("/workspace"); err == nil && fi.IsDir() {
			cfg.Workdir = "/workspace"
		} else if wd, err := os.Getwd(); err == nil {
			cfg.Workdir = wd
		} else {
			cfg.Workdir = "/"
		}
	}
	if fi, err := os.Stat(cfg.Workdir); err != nil || !fi.IsDir() {
		if wd, err := os.Getwd(); err == nil {
			cfg.Workdir = wd
		}
	}
	cfg.Workdir = filepath.Clean(cfg.Workdir)
	if cfg.MaxTimeout < cfg.DefaultTimeout {
		cfg.MaxTimeout = cfg.DefaultTimeout
	}
	if cfg.JobsDir == "" {
		if stateDir := envString("WB_STATE_DIR", ""); stateDir != "" {
			cfg.JobsDir = filepath.Join(stateDir, "jobs")
		} else {
			cfg.JobsDir = filepath.Join(cfg.Workdir, ".wbexec-jobs")
		}
	}
	if cfg.JobMaxTimeout < cfg.JobTimeout {
		cfg.JobMaxTimeout = cfg.JobTimeout
	}
	if cfg.ArtifactRetention <= 0 {
		cfg.ArtifactRetention = 20
	}
	if cfg.PacksDir == "" {
		cfg.PacksDir = filepath.Join(filepath.Dir(cfg.JobsDir), "packs")
	}
	if cfg.Shell == "" {
		for _, candidate := range []string{"/bin/bash", "/usr/bin/bash", "/bin/sh"} {
			if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
				cfg.Shell = candidate
				break
			}
		}
		if cfg.Shell == "" {
			if p, err := lookPath("bash"); err == nil && p != "" {
				cfg.Shell = p
			} else if p, err := lookPath("sh"); err == nil && p != "" {
				cfg.Shell = p
			} else {
				cfg.Shell = "sh"
			}
		}
	}
	return cfg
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

func envFloat(name string, fallback float64) float64 {
	v, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || f <= 0 {
		return fallback
	}
	return f
}
