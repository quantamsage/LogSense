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

	"logsense/internal/ai"
	"logsense/internal/auth"
	"logsense/internal/config"
	"logsense/internal/database"
	"logsense/internal/incident"
	"logsense/internal/ingest"
	"logsense/internal/investigation"
	"logsense/internal/logstore"
	"logsense/internal/tools"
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

	invStore := investigation.NewSQLStore(db)
	if n, err := invStore.MarkInterrupted(ctx, time.Now()); err != nil {
		return fmt.Errorf("recover interrupted investigations: %w", err)
	} else if n > 0 {
		logger.Warn("marked investigations interrupted by the last shutdown as failed", "count", n)
	}
	provider, err := newProvider(cfg.AI, logger)
	if err != nil {
		return err
	}
	investigations := newInvestigations(cfg.AI, provider, logs, invStore, logger)
	reports := incident.NewGenerator(incident.GeneratorOptions{
		Provider: provider, Investigations: investigations, Logs: logs, Store: incident.NewStore(db),
		Timeout: cfg.AI.Timeout, Logger: logger,
	})

	server, err := web.New(web.Options{
		Auth:           authService,
		Logs:           logs,
		Ingester:       ingester,
		Investigations: investigations,
		Reports:        reports,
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
	serveErr := web.Serve(ctx, web.NewHTTPServer(server.Handler(), logger), ln, cfg.ShutdownTimeout, logger)
	// Running investigations are cancelled and recorded as failed before the
	// database closes; anything still running after the grace period is
	// marked interrupted at the next start.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := investigations.Shutdown(shutdownCtx); err != nil {
		logger.Warn("investigations still running at shutdown", "err", err)
	}
	if serveErr != nil {
		return serveErr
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

// newProvider returns the configured AI provider, or nil without an API key
// (and without the dev-only demo provider): investigation and report pages
// then say AI is not configured.
func newProvider(cfg config.AIConfig, logger *slog.Logger) (ai.Provider, error) {
	switch {
	case cfg.Provider == config.ProviderDemo:
		logger.Warn("AI uses the development demo provider: answers and reports are templated, not AI analysis")
		return ai.Demo{}, nil
	case cfg.APIKey != "":
		p, err := ai.NewAnthropic(ai.AnthropicConfig{
			APIKey: string(cfg.APIKey), Model: cfg.Model, MaxTokens: cfg.MaxTokens, Effort: cfg.Effort,
		})
		if err != nil {
			return nil, fmt.Errorf("AI provider: %w", err)
		}
		return p, nil
	}
	return nil, nil
}

// newInvestigations builds the investigation service. With a nil provider it
// has no engine.
func newInvestigations(cfg config.AIConfig, provider ai.Provider, logs *logstore.Store, store *investigation.SQLStore, logger *slog.Logger) *investigation.Service {
	var engine *investigation.Engine
	if provider != nil {
		engine = investigation.NewEngine(provider, tools.New(logs, logger), investigation.EngineConfig{
			MaxToolCalls: cfg.MaxToolCalls, Logger: logger,
		})
		logger.Info("AI investigations enabled", "model", engine.ModelName(), "max_tool_calls", cfg.MaxToolCalls, "timeout", cfg.Timeout)
	} else {
		logger.Info("AI investigations disabled: LOGSENSE_ANTHROPIC_API_KEY is not set")
	}
	return investigation.NewService(investigation.ServiceOptions{
		Engine: engine, Store: store, Timeout: cfg.Timeout, Logger: logger,
	})
}
