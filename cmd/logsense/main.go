// Command logsense runs the LogSense web application.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"logsense/internal/auth"
	"logsense/internal/config"
	"logsense/internal/database"
	"logsense/internal/ingest"
	"logsense/internal/logstore"
	"logsense/internal/web"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "logsense:", err)
		os.Exit(1)
	}
}

func run() error {
	if err := config.LoadDotEnv(".env"); err != nil {
		return err
	}
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))

	// Cancelled on Ctrl+C / SIGTERM, which triggers graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := database.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	version, _ := database.CurrentVersion(ctx, db)
	logger.Info("database ready", "path", cfg.DatabasePath, "schema_version", version)

	authService, err := auth.NewService(db, cfg.SessionTTL)
	if err != nil {
		return err
	}
	go cleanExpiredSessions(ctx, authService, logger)

	logs := logstore.New(db)
	if n, err := logs.MarkInterrupted(ctx, time.Now()); err != nil {
		return fmt.Errorf("recover interrupted uploads: %w", err)
	} else if n > 0 {
		logger.Warn("marked uploads interrupted by the last shutdown as failed", "count", n)
	}
	// Rows stored before message patterns existed get them now (no-op afterwards).
	if n, err := logs.BackfillMessagePatterns(ctx); err != nil {
		return fmt.Errorf("backfill message patterns: %w", err)
	} else if n > 0 {
		logger.Info("backfilled message patterns", "rows", n)
	}
	ingester := ingest.NewIngester(logs, ingest.Options{MaxBytes: cfg.MaxUploadBytes})

	server, err := web.New(web.Options{
		Auth:           authService,
		Logs:           logs,
		Ingester:       ingester,
		Logger:         logger,
		CookieSecure:   cfg.CookieSecure,
		MaxUploadBytes: cfg.MaxUploadBytes,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	logger.Info("listening", "addr", "http://"+ln.Addr().String())
	if err := web.Serve(ctx, web.NewHTTPServer(server.Handler(), logger), ln, cfg.ShutdownTimeout, logger); err != nil {
		return err
	}
	logger.Info("stopped")
	return nil
}

// cleanExpiredSessions periodically deletes expired sessions until ctx ends.
func cleanExpiredSessions(ctx context.Context, svc *auth.Service, logger *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if n, err := svc.DeleteExpiredSessions(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("clean expired sessions", "err", err)
		} else if n > 0 {
			logger.Info("removed expired sessions", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
