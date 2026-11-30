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

// route is one entry of the route table. Every route is listed here, and
// the security tests walk this table: each state-changing route must reject
// requests without a CSRF token, each user route must require a login, and
// each route with an {id} must hide other users' resources. A new route is
// covered automatically (and the isolation test fails until it knows which
// resource the {id} names).
type route struct {
	// pattern is a net/http pattern: "METHOD /path".
	pattern string
	handler http.Handler
	// public routes are reachable without logging in.
	public bool
}

func (s *Server) routes() []route {
	user := func(pattern string, h http.HandlerFunc) route {
		return route{pattern: pattern, handler: s.requireUser(h)}
	}
	public := func(pattern string, h http.Handler) route {
		return route{pattern: pattern, handler: h, public: true}
	}
	return []route{
		public("GET /static/", staticHandler()),
		public("GET /healthz", http.HandlerFunc(s.handleHealth)),
		public("GET /login", http.HandlerFunc(s.handleLoginPage)),
		public("POST /login", http.HandlerFunc(s.handleLogin)),
		public("GET /register", http.HandlerFunc(s.handleRegisterPage)),
		public("POST /register", http.HandlerFunc(s.handleRegister)),
		public("POST /logout", http.HandlerFunc(s.handleLogout)),

		user("GET /{$}", s.handleDashboard),
		user("GET /uploads", s.handleUploadList),
		user("GET /uploads/new", s.handleUploadForm),
		user("POST /uploads", s.handleUpload),
		user("GET /uploads/{id}", s.handleUploadDetail),
		user("POST /uploads/{id}/delete", s.handleDeleteUpload),
		user("GET /logs", s.handleExplorer),
		user("GET /logs/{id}", s.handleLogDetail),
		user("GET /investigate", s.handleInvestigatePage),
		user("GET /investigations", s.handleInvestigationList),
		user("POST /investigations", s.handleStartInvestigation),
		user("GET /investigations/{id}", s.handleInvestigationDetail),
		user("GET /investigations/{id}/status", s.handleInvestigationStatus),
		user("POST /investigations/{id}/follow-ups", s.handleFollowUp),
		user("POST /investigations/{id}/reports", s.handleGenerateReport),
		user("GET /reports", s.handleReportList),
		user("GET /reports/{id}", s.handleReportDetail),
		user("GET /reports/{id}/report.md", s.handleReportMarkdown),
		user("GET /reports/{id}/report.json", s.handleReportJSON),
	}
}

// Handler returns the fully wired HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, rt := range s.routes() {
		mux.Handle(rt.pattern, rt.handler)
	}

	// Anything unmatched gets the HTML 404 page.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { s.renderError(w, r, http.StatusNotFound) })

	var h http.Handler = mux
	h = s.csrfProtect(h)
	h = s.loadUser(h)
	h = s.securityHeaders(h)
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
