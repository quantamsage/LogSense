package web

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"logsense/internal/auth"
	"logsense/internal/database"
	"logsense/internal/incident"
	"logsense/internal/ingest"
	"logsense/internal/investigation"
	"logsense/internal/logstore"
)

const password = "correct-horse-battery"

// testMaxUpload is the upload limit used by the web tests.
const testMaxUpload = 64 * 1024

type testEnv struct {
	srv  *httptest.Server
	auth *auth.Service
	logs *logstore.Store
	db   *sql.DB
	// server is the Server behind srv (for route-table tests).
	server *Server
}

// envOptions configures a test server.
type envOptions struct {
	// investigations, when non-nil, builds the investigation service.
	investigations func(*sql.DB, *logstore.Store) *investigation.Service
	// reports, when non-nil, builds the report generator.
	reports func(*sql.DB, *logstore.Store, *investigation.Service) *incident.Generator
	// maxUpload overrides testMaxUpload.
	maxUpload int64
}

func newEnv(t *testing.T) *testEnv { return newEnvWith(t, nil) }

// newEnvWith builds a test server; investigations, when non-nil, builds the
// investigation service from the test database.
func newEnvWith(t *testing.T, investigations func(*sql.DB, *logstore.Store) *investigation.Service) *testEnv {
	t.Helper()
	return newEnvOpts(t, envOptions{investigations: investigations})
}

func newEnvOpts(t *testing.T, o envOptions) *testEnv {
	t.Helper()
	if o.maxUpload == 0 {
		o.maxUpload = testMaxUpload
	}
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	authSvc, err := auth.NewService(db, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	logs := logstore.New(db)
	var inv *investigation.Service
	if o.investigations != nil {
		inv = o.investigations(db, logs)
	}
	var reports *incident.Generator
	if o.reports != nil {
		reports = o.reports(db, logs, inv)
	}
	s, err := New(Options{
		Investigations: inv, Reports: reports,
		Auth: authSvc, Logs: logs, Logger: logger, MaxUploadBytes: o.maxUpload,
		Ingester: ingest.NewIngester(logs, ingest.Options{MaxBytes: o.maxUpload, BatchSize: 50}),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &testEnv{srv: srv, auth: authSvc, logs: logs, db: db, server: s}
}

// client returns a browser-like client: cookie jar, no automatic redirects.
func (e *testEnv) client(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var csrfRe = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

func get(t *testing.T, c *http.Client, url string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func csrfToken(t *testing.T, c *http.Client, pageURL string) string {
	t.Helper()
	_, body := get(t, c, pageURL)
	m := csrfRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no CSRF token on %s", pageURL)
	}
	return m[1]
}

func post(t *testing.T, c *http.Client, target string, form url.Values, headers ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func (e *testEnv) register(t *testing.T, c *http.Client, email string) *http.Response {
	t.Helper()
	token := csrfToken(t, c, e.srv.URL+"/register")
	resp, _ := post(t, c, e.srv.URL+"/register", url.Values{
		"email": {email}, "password": {password}, "confirm_password": {password}, "csrf_token": {token},
	})
	return resp
}

func (e *testEnv) login(t *testing.T, c *http.Client, email, pw, next string) (*http.Response, string) {
	t.Helper()
	token := csrfToken(t, c, e.srv.URL+"/login")
	return post(t, c, e.srv.URL+"/login", url.Values{
		"email": {email}, "password": {pw}, "next": {next}, "csrf_token": {token},
	})
}

func cookieValue(c *http.Client, rawURL, name string) string {
	u, _ := url.Parse(rawURL)
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == name {
			return ck.Value
		}
	}
	return ""
}

// ------------------------------------------------------------------ auth flow

func TestRegisterLogsInAndShowsDashboard(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	resp := e.register(t, c, "Alice@Example.com")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("register: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body := get(t, c, e.srv.URL+"/")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "alice@example.com") {
		t.Fatalf("dashboard: %d", resp.StatusCode)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("authenticated page is cacheable")
	}
}

func TestSessionCookieAttributes(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	resp := e.register(t, c, "alice@example.com")
	var session *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookie {
			session = ck
		}
	}
	if session == nil || !session.HttpOnly || session.SameSite != http.SameSiteLaxMode || session.Path != "/" {
		t.Fatalf("bad session cookie: %+v", session)
	}
}

func TestRegisterValidation(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	token := csrfToken(t, c, e.srv.URL+"/register")
	cases := []struct {
		form url.Values
		want string
	}{
		{url.Values{"email": {"bad"}, "password": {password}, "confirm_password": {password}}, "valid email"},
		{url.Values{"email": {"a@b.io"}, "password": {"short"}, "confirm_password": {"short"}}, "at least 8"},
		{url.Values{"email": {"a@b.io"}, "password": {password}, "confirm_password": {"different!"}}, "do not match"},
	}
	for _, tc := range cases {
		tc.form.Set("csrf_token", token)
		resp, body := post(t, c, e.srv.URL+"/register", tc.form)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, tc.want) {
			t.Errorf("%v: status %d, body missing %q", tc.form, resp.StatusCode, tc.want)
		}
		if strings.Contains(body, password) {
			t.Error("password echoed back into the page")
		}
	}
}

func TestDuplicateRegistration(t *testing.T) {
	e := newEnv(t)
	e.register(t, e.client(t), "alice@example.com")
	resp := e.register(t, e.client(t), "ALICE@example.com")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate registration: %d", resp.StatusCode)
	}
}

func TestLoginLogout(t *testing.T) {
	e := newEnv(t)
	e.register(t, e.client(t), "alice@example.com")

	c := e.client(t)
	resp, body := e.login(t, c, "alice@example.com", "wrong-password", "")
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "invalid email or password") {
		t.Fatalf("bad password: %d", resp.StatusCode)
	}
	resp, _ = e.login(t, c, "alice@example.com", password, "")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("login: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if r, _ := get(t, c, e.srv.URL+"/"); r.StatusCode != http.StatusOK {
		t.Fatalf("dashboard after login: %d", r.StatusCode)
	}

	oldSession := cookieValue(c, e.srv.URL, sessionCookie)
	token := csrfToken(t, c, e.srv.URL+"/")
	resp, _ = post(t, c, e.srv.URL+"/logout", url.Values{"csrf_token": {token}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if r, _ := get(t, c, e.srv.URL+"/"); r.StatusCode != http.StatusSeeOther {
		t.Fatal("dashboard still accessible after logout")
	}
	// The old token is revoked server-side, not just removed from the browser.
	if _, err := e.auth.UserForSession(context.Background(), oldSession); !errors.Is(err, auth.ErrNoSession) {
		t.Fatal("session still valid on the server after logout")
	}
}

func TestLoginRotatesSession(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	e.register(t, c, "alice@example.com")
	before := cookieValue(c, e.srv.URL, sessionCookie)
	// Post the login form while still holding the old session (the session
	// fixation scenario); /login itself would redirect a logged-in user.
	token := csrfToken(t, c, e.srv.URL+"/")
	post(t, c, e.srv.URL+"/login", url.Values{"email": {"alice@example.com"}, "password": {password}, "csrf_token": {token}})
	after := cookieValue(c, e.srv.URL, sessionCookie)
	if before == "" || before == after {
		t.Fatal("login did not issue a new session token")
	}
	if _, err := e.auth.UserForSession(context.Background(), before); !errors.Is(err, auth.ErrNoSession) {
		t.Fatal("previous session not revoked at login")
	}
}

func TestLoginRedirectsToSafeNext(t *testing.T) {
	e := newEnv(t)
	e.register(t, e.client(t), "alice@example.com")
	for next, want := range map[string]string{
		"/healthz":              "/healthz",
		"//evil.example/":       "/",
		"https://evil.example/": "/",
		"/\\evil.example":       "/",
		"javascript:alert(1)":   "/",
	} {
		resp, _ := e.login(t, e.client(t), "alice@example.com", password, next)
		if got := resp.Header.Get("Location"); got != want {
			t.Errorf("next=%q redirected to %q, want %q", next, got, want)
		}
	}
}

func TestLoggedInUserSkipsAuthPages(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	e.register(t, c, "alice@example.com")
	for _, p := range []string{"/login", "/register"} {
		if r, _ := get(t, c, e.srv.URL+p); r.StatusCode != http.StatusSeeOther {
			t.Errorf("%s: %d, want redirect", p, r.StatusCode)
		}
	}
}

// ------------------------------------------------------------------ protection

func TestProtectedRoutesRequireLogin(t *testing.T) {
	e := newEnv(t)
	resp, _ := get(t, e.client(t), e.srv.URL+"/")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("anonymous dashboard: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestForgedOrExpiredSessionIsRejected(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	u, _ := url.Parse(e.srv.URL)
	c.Jar.SetCookies(u, []*http.Cookie{{Name: sessionCookie, Value: "forged-token"}})
	resp, _ := get(t, c, e.srv.URL+"/")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("forged session accepted: %d", resp.StatusCode)
	}
}

func TestCSRFRequired(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	get(t, c, e.srv.URL+"/register") // receive a CSRF cookie
	form := url.Values{"email": {"a@b.io"}, "password": {password}, "confirm_password": {password}}

	resp, _ := post(t, c, e.srv.URL+"/register", form)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing token: %d", resp.StatusCode)
	}
	form.Set("csrf_token", strings.Repeat("A", 43))
	resp, _ = post(t, c, e.srv.URL+"/register", form)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
	// A valid token from a different browser does not match this cookie.
	form.Set("csrf_token", csrfToken(t, e.client(t), e.srv.URL+"/register"))
	resp, _ = post(t, c, e.srv.URL+"/register", form)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign token: %d", resp.StatusCode)
	}
}

func TestCSRFNoCookie(t *testing.T) {
	e := newEnv(t)
	token := csrfToken(t, e.client(t), e.srv.URL+"/login")
	resp, _ := post(t, e.client(t), e.srv.URL+"/login", url.Values{"csrf_token": {token}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("token without cookie: %d", resp.StatusCode)
	}
}

func TestCrossOriginPostRejected(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	e.register(t, c, "alice@example.com")
	token := csrfToken(t, c, e.srv.URL+"/")
	resp, _ := post(t, c, e.srv.URL+"/logout", url.Values{"csrf_token": {token}}, "Origin", "https://evil.example")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin logout: %d", resp.StatusCode)
	}
	resp, _ = post(t, c, e.srv.URL+"/logout", url.Values{"csrf_token": {token}}, "Origin", e.srv.URL)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("same-origin logout: %d", resp.StatusCode)
	}
}

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	resp, _ := get(t, e.client(t), e.srv.URL+"/login")
	for h, want := range map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'self'",
	} {
		if !strings.Contains(resp.Header.Get(h), want) {
			t.Errorf("%s = %q", h, resp.Header.Get(h))
		}
	}
}

func TestHTMLIsEscaped(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	token := csrfToken(t, c, e.srv.URL+"/login")
	_, body := post(t, c, e.srv.URL+"/login", url.Values{
		"email": {`"><script>alert(1)</script>`}, "password": {"x"}, "csrf_token": {token},
	})
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("unescaped user input in page")
	}
}

func TestNotFoundAndStatic(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	if r, body := get(t, c, e.srv.URL+"/no/such/page"); r.StatusCode != http.StatusNotFound || !strings.Contains(body, "does not exist") {
		t.Fatalf("404 page: %d", r.StatusCode)
	}
	if r, _ := get(t, c, e.srv.URL+"/static/css/style.css"); r.StatusCode != http.StatusOK {
		t.Fatalf("stylesheet: %d", r.StatusCode)
	}
	if r, _ := get(t, c, e.srv.URL+"/static/../templates/layout.html"); r.StatusCode == http.StatusOK {
		t.Fatal("templates reachable through static path")
	}
	if r, _ := get(t, c, e.srv.URL+"/healthz"); r.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %d", r.StatusCode)
	}
}

// ------------------------------------------------------------------ lifecycle

func TestServeShutsDownGracefully(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Write([]byte("done"))
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, NewHTTPServer(slow, logger), ln, 5*time.Second, logger) }()

	// Start a request, then cancel while it is in flight.
	result := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			result <- "error: " + err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		result <- string(b)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	if got := <-result; got != "done" {
		t.Fatalf("in-flight request was not completed: %s", got)
	}
	if err := <-done; err != nil {
		t.Fatalf("Serve returned %v", err)
	}
}
