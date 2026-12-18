// Command edge-helper answers internal auth_request calls from nginx.
//
// It never proxies application traffic. Service-specific hooks are loaded from
// the JSON file named by EDGE_HOOKS_FILE (or EDGE_HOOKS_FILE may be empty).
//
// When EDGE_LOG_FILE is set, logs are appended to that file instead of stderr
// and the file is reopened on SIGUSR1 (sent by wbstack after log rotation).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"connect/internal/edge"
	"connect/internal/logfile"
)

func main() {
	cfg, err := edge.LoadConfig()
	sink, openErr := logfile.Open(os.Getenv("EDGE_LOG_FILE"))
	if openErr != nil {
		fmt.Fprintf(os.Stderr, "edge-helper: cannot open log file: %v; logging to stderr\n", openErr)
	}
	logger := slog.New(slog.NewTextHandler(sink, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err != nil {
		logger.Error("failed to load hooks", "file", cfg.HooksFile, "err", err)
		os.Exit(1)
	}

	srv := edge.NewServer(cfg, logger)
	httpServer := &http.Server{
		Addr:              cfg.ListenAddr(),
		Handler:           srv,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	logger.Info("wb-connect-edge-helper listening",
		"version", edge.Version,
		"addr", cfg.ListenAddr(),
		"hooks_file", cfg.HooksFile,
		"hooks", len(cfg.Hooks),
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

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		logger.Warn("graceful shutdown failed", "err", err)
		_ = httpServer.Close()
	}
}
