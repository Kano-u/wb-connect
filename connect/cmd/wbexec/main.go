// Command wbexec is a standalone HTTP exec bridge for disposable Linux sandboxes.
//
// It exposes a small control-plane API used by AI agents behind the WorkBuddy
// share-link gateway:
//
//	GET  /              service info
//	GET  /healthz       health and limits
//	POST /__exec        {"cmd": "...", "cwd": "...", "timeout": 120, "env": {...}}
//	POST /__upload?path=<remote>
//	GET  /__download?path=<remote>
//
// Aliases without the "__" prefix (/exec, /upload, /download) are supported as
// well. All behaviour is controlled by WB_* environment variables; see
// internal/wbexec/config.go.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"connect/internal/wbexec"
)

func main() {
	cfg := wbexec.LoadConfig()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	srv, err := wbexec.NewServer(cfg, logger)
	if err != nil {
		logger.Error("init failed", "err", err)
		os.Exit(1)
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr(),
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No ReadTimeout/WriteTimeout: uploads and command execution can be
		// long-running and are bounded by their own limits/contexts.
	}

	logger.Info("workbuddy-exec listening",
		"version", wbexec.Version,
		"addr", cfg.ListenAddr(),
		"default_cwd", cfg.Workdir,
		"max_timeout_s", cfg.MaxTimeout.Seconds(),
		"max_output_bytes", cfg.MaxOutput,
		"token_required", cfg.Token != "",
	)

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpServer.ListenAndServe()
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-stop:
		logger.Info("shutting down", "signal", sig.String())
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server failed", "err", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		logger.Warn("graceful shutdown failed", "err", err)
		_ = httpServer.Close()
	}
}
