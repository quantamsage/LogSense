// Package web contains the HTTP layer: routing, middleware, templates and
// handlers. Business logic lives in other packages; handlers only translate
// between HTTP and those services.
package web

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"logsense/internal/auth"
	"logsense/internal/incident"
	"logsense/internal/ingest"
	"logsense/internal/investigation"
	"logsense/internal/logstore"
)

// Server holds the dependencies shared by all handlers.
type Server struct {
	auth           *auth.Service
	logs           *logstore.Store
	ingester       *ingest.Ingester
	investigations *investigation.Service
	reports        *incident.Generator
	logger         *slog.Logger
	pages          *pageSet
	cookieSecure   bool
	maxUploadBytes int64
	throttle       *throttle
}

// Options configures a Server.
type Options struct {
	Auth     *auth.Service
	Logs     *logstore.Store
	Ingester *ingest.Ingester
	// Investigations may be nil (or have no engine): the investigation pages
	// then say AI is not configured.
	Investigations *investigation.Service
	// Reports may be nil (or disabled): report pages then say AI is not
	// configured.
	Reports        *incident.Generator
	Logger         *slog.Logger
	CookieSecure   bool
	MaxUploadBytes int64
	// Now is the clock for login throttling (tests); default time.Now.
	Now func() time.Time
}

// New builds a Server and parses all templates up front so template errors
// fail at startup rather than on first request.
func New(opts Options) (*Server, error) {
	pages, err := loadPages()
	if err != nil {
		return nil, err
	}
	return &Server{
		auth:           opts.Auth,
		logs:           opts.Logs,
		ingester:       opts.Ingester,
		investigations: opts.Investigations,
		reports:        opts.Reports,
		logger:         opts.Logger,
		pages:          pages,
		cookieSecure:   opts.CookieSecure,
		maxUploadBytes: opts.MaxUploadBytes,
		throttle:       newThrottle(opts.Now),
	}, nil
}

// Handler returns the fully wired HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /static/", staticHandler())
	mux.HandleFunc("GET /healthz", s.handleHealth)

	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("GET /register", s.handleRegisterPage)
	mux.HandleFunc("POST /register", s.handleRegister)
	mux.HandleFunc("POST /logout", s.handleLogout)

	mux.Handle("GET /{$}", s.requireUser(http.HandlerFunc(s.handleDashboard)))
	mux.Handle("GET /uploads", s.requireUser(http.HandlerFunc(s.handleUploadList)))
	mux.Handle("GET /uploads/new", s.requireUser(http.HandlerFunc(s.handleUploadForm)))
	mux.Handle("POST /uploads", s.requireUser(http.HandlerFunc(s.handleUpload)))
	mux.Handle("GET /uploads/{id}", s.requireUser(http.HandlerFunc(s.handleUploadDetail)))
	mux.Handle("POST /uploads/{id}/delete", s.requireUser(http.HandlerFunc(s.handleDeleteUpload)))
	mux.Handle("GET /logs", s.requireUser(http.HandlerFunc(s.handleExplorer)))
	mux.Handle("GET /logs/{id}", s.requireUser(http.HandlerFunc(s.handleLogDetail)))
	mux.Handle("GET /investigate", s.requireUser(http.HandlerFunc(s.handleInvestigatePage)))
	mux.Handle("GET /investigations", s.requireUser(http.HandlerFunc(s.handleInvestigationList)))
	mux.Handle("POST /investigations", s.requireUser(http.HandlerFunc(s.handleStartInvestigation)))
	mux.Handle("GET /investigations/{id}", s.requireUser(http.HandlerFunc(s.handleInvestigationDetail)))
	mux.Handle("GET /investigations/{id}/status", s.requireUser(http.HandlerFunc(s.handleInvestigationStatus)))
	mux.Handle("POST /investigations/{id}/follow-ups", s.requireUser(http.HandlerFunc(s.handleFollowUp)))
	mux.Handle("POST /investigations/{id}/reports", s.requireUser(http.HandlerFunc(s.handleGenerateReport)))
	mux.Handle("GET /reports", s.requireUser(http.HandlerFunc(s.handleReportList)))
	mux.Handle("GET /reports/{id}", s.requireUser(http.HandlerFunc(s.handleReportDetail)))
	mux.Handle("GET /reports/{id}/report.md", s.requireUser(http.HandlerFunc(s.handleReportMarkdown)))
	mux.Handle("GET /reports/{id}/report.json", s.requireUser(http.HandlerFunc(s.handleReportJSON)))

	// Anything unmatched gets the HTML 404 page.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { s.renderError(w, r, http.StatusNotFound) })

	var h http.Handler = mux
	h = s.csrfProtect(h)
	h = s.loadUser(h)
	h = securityHeaders(h)
	h = s.logRequests(h)
	h = s.recoverPanics(h)
	return h
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("ok\n")) //nolint:errcheck
}

// Serve runs srv on ln until ctx is cancelled, then shuts down gracefully,
// giving in-flight requests up to shutdownTimeout to finish.
func Serve(ctx context.Context, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration, logger *slog.Logger) error {
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case err := <-errCh:
		return err // failed to serve (not a shutdown)
	case <-ctx.Done():
	}

	logger.Info("shutting down", "timeout", shutdownTimeout)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// NewHTTPServer returns an http.Server with conservative timeouts.
func NewHTTPServer(handler http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}
