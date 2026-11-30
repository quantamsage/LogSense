package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"logsense/internal/auth"
	"logsense/internal/database"
	"logsense/internal/logstore"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestLimiterWindows(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	l := newLimiter(time.Minute, 2, clock.Now)
	if b, _ := l.blocked("k"); b {
		t.Fatal("blocked before any event")
	}
	l.add("k")
	l.add("k")
	b, wait := l.blocked("k")
	if !b || wait != time.Minute {
		t.Fatalf("blocked=%v wait=%v", b, wait)
	}
	if b, _ := l.blocked("other"); b {
		t.Fatal("keys are not independent")
	}
	clock.Advance(time.Minute)
	if b, _ := l.blocked("k"); b {
		t.Fatal("window did not expire")
	}
	l.add("k")
	l.reset("k")
	if b, _ := l.blocked("k"); b {
		t.Fatal("reset did not clear")
	}
}

// throttleEnv is a server with a fake clock, driven through its handler so
// tests can choose the client IP.
type throttleEnv struct {
	h     http.Handler
	clock *fakeClock
}

const testCSRF = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" // 43 chars, valid format

func newThrottleEnv(t *testing.T) *throttleEnv {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "throttle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	authSvc, err := auth.NewService(db, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authSvc.Register(context.Background(), "alice@example.com", password); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s, err := New(Options{Auth: authSvc, Logs: logstore.New(db), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxUploadBytes: testMaxUpload, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	return &throttleEnv{h: s.Handler(), clock: clock}
}

func (e *throttleEnv) post(path, ip string, form url.Values) *httptest.ResponseRecorder {
	form.Set("csrf_token", testCSRF)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: csrfCookie, Value: testCSRF})
	req.RemoteAddr = ip + ":40000"
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *throttleEnv) login(ip, email, pw string) int {
	return e.post("/login", ip, url.Values{"email": {email}, "password": {pw}}).Code
}

func TestLoginThrottlingPerAccountAndIP(t *testing.T) {
	e := newThrottleEnv(t)
	const attacker, owner = "203.0.113.9", "198.51.100.7"

	for i := 0; i < loginPairLimit; i++ {
		if code := e.login(attacker, "alice@example.com", "wrong-password"); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i+1, code)
		}
	}
	// Now even the right password is refused from that IP, without a
	// password check, and the answer says when to retry.
	rec := e.post("/login", attacker, url.Values{"email": {"Alice@Example.com "}, "password": {password}})
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), "Too many failed login attempts. Try again in 15 minutes.") {
		t.Fatalf("throttled login: %d %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	// Unknown accounts get the same answer (no account enumeration).
	for i := 0; i < loginPairLimit; i++ {
		e.login(attacker, "nobody@example.com", "x")
	}
	if code := e.login(attacker, "nobody@example.com", "x"); code != http.StatusTooManyRequests {
		t.Fatalf("unknown account: %d", code)
	}
	// The owner, from another IP, is not locked out.
	if code := e.login(owner, "alice@example.com", password); code != http.StatusSeeOther {
		t.Fatalf("owner from another IP: %d", code)
	}

	// Per-IP limit across accounts (password spraying).
	sprayer := "192.0.2.1"
	for i := 0; i < loginIPLimit; i++ {
		e.login(sprayer, "user"+string(rune('a'+i))+"@example.com", "x")
	}
	if code := e.login(sprayer, "fresh@example.com", "x"); code != http.StatusTooManyRequests {
		t.Fatalf("spraying IP: %d", code)
	}

	// The window expires.
	e.clock.Advance(loginWindow)
	if code := e.login(attacker, "alice@example.com", password); code != http.StatusSeeOther {
		t.Fatalf("after the window: %d", code)
	}
}

func TestLoginThrottlingPerAccountAcrossIPs(t *testing.T) {
	e := newThrottleEnv(t)
	// Many IPs, a few attempts each: the account limit stops them.
	for i := 0; i < loginAccountLimit; i++ {
		ip := "10.0.0." + string(rune('1'+i%9)) + string(rune('0'+i/9))
		e.login(ip, "alice@example.com", "wrong")
	}
	if code := e.login("10.9.9.9", "alice@example.com", "wrong"); code != http.StatusTooManyRequests {
		t.Fatalf("distributed guessing: %d", code)
	}
}

func TestRegistrationThrottledPerIP(t *testing.T) {
	e := newThrottleEnv(t)
	for i := 0; i < registerIPLimit; i++ {
		email := "new" + string(rune('a'+i)) + "@example.com"
		if rec := e.post("/register", "203.0.113.50", url.Values{"email": {email}, "password": {password}, "confirm_password": {password}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("register %d: %d", i, rec.Code)
		}
	}
	rec := e.post("/register", "203.0.113.50", url.Values{"email": {"one-more@example.com"}, "password": {password}, "confirm_password": {password}})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "Too many accounts") {
		t.Fatalf("over the limit: %d", rec.Code)
	}
	if rec := e.post("/register", "203.0.113.51", url.Values{"email": {"other-ip@example.com"}, "password": {password}, "confirm_password": {password}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("other IP: %d", rec.Code)
	}
}
