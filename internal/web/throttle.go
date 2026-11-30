package web

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Login throttling limits failed password attempts in memory, with fixed
// windows per key:
//
//   - per account and client IP: 5 failures per 15 minutes (one attacker
//     guessing one password);
//   - per client IP: 20 failures per 15 minutes (one attacker trying many
//     accounts);
//   - per account: 20 failures per 15 minutes (many IPs against one
//     account). This bound is deliberately higher than the pair bound, so
//     a single attacker hits their own limit long before they can lock the
//     real owner out.
//
// While any of them is exhausted the login form answers 429 without
// checking the password (so no bcrypt work is done). A successful login
// clears the account+IP counter. Registration is limited to 10 accounts per
// IP per hour, since every registration costs a bcrypt hash.
//
// Counters live in process memory: they reset on restart and are not shared
// between instances, which is enough for a single-process deployment. The
// client IP is the TCP peer address; behind a reverse proxy every client
// shares the proxy's address, so put the limits in the proxy instead.
const (
	loginWindow        = 15 * time.Minute
	loginPairLimit     = 5
	loginIPLimit       = 20
	loginAccountLimit  = 20
	registerWindow     = time.Hour
	registerIPLimit    = 10
	maxThrottleEntries = 100_000
)

// limiter counts events per key in fixed windows.
type limiter struct {
	mu     sync.Mutex
	window time.Duration
	limit  int
	now    func() time.Time
	hits   map[string]*counter
}

type counter struct {
	n     int
	start time.Time
}

func newLimiter(window time.Duration, limit int, now func() time.Time) *limiter {
	return &limiter{window: window, limit: limit, now: now, hits: map[string]*counter{}}
}

// blocked reports whether key has used up its limit and, if so, how long
// until the window resets.
func (l *limiter) blocked(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.hits[key]
	if !ok {
		return false, 0
	}
	now := l.now()
	if now.Sub(c.start) >= l.window {
		delete(l.hits, key)
		return false, 0
	}
	if c.n >= l.limit {
		return true, c.start.Add(l.window).Sub(now)
	}
	return false, 0
}

// add records one event for key.
func (l *limiter) add(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	c, ok := l.hits[key]
	if !ok || now.Sub(c.start) >= l.window {
		if !ok && len(l.hits) >= maxThrottleEntries {
			l.sweep(now)
		}
		l.hits[key] = &counter{n: 1, start: now}
		return
	}
	c.n++
}

func (l *limiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
}

// sweep drops expired windows; if the map is still full (a flood of
// distinct keys), it is cleared rather than allowed to grow without bound.
func (l *limiter) sweep(now time.Time) {
	for k, c := range l.hits {
		if now.Sub(c.start) >= l.window {
			delete(l.hits, k)
		}
	}
	if len(l.hits) >= maxThrottleEntries {
		clear(l.hits)
	}
}

// throttle holds the login and registration limiters.
type throttle struct {
	pair, ip, account *limiter
	register          *limiter
}

func newThrottle(now func() time.Time) *throttle {
	if now == nil {
		now = time.Now
	}
	return &throttle{
		pair:     newLimiter(loginWindow, loginPairLimit, now),
		ip:       newLimiter(loginWindow, loginIPLimit, now),
		account:  newLimiter(loginWindow, loginAccountLimit, now),
		register: newLimiter(registerWindow, registerIPLimit, now),
	}
}

func accountKey(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// clientIP is the TCP peer address without the port.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// loginBlocked reports whether a login attempt must be refused and for how
// long.
func (t *throttle) loginBlocked(email, ip string) (bool, time.Duration) {
	acct := accountKey(email)
	var wait time.Duration
	blocked := false
	for _, c := range []struct {
		l   *limiter
		key string
	}{{t.pair, acct + "\x00" + ip}, {t.ip, ip}, {t.account, acct}} {
		if b, d := c.l.blocked(c.key); b {
			blocked = true
			wait = max(wait, d)
		}
	}
	return blocked, wait
}

func (t *throttle) loginFailed(email, ip string) {
	acct := accountKey(email)
	t.pair.add(acct + "\x00" + ip)
	t.ip.add(ip)
	t.account.add(acct)
}

func (t *throttle) loginSucceeded(email, ip string) {
	t.pair.reset(accountKey(email) + "\x00" + ip)
}

// retryMinutes rounds a wait up to whole minutes for messages.
func retryMinutes(d time.Duration) int {
	m := int((d + time.Minute - 1) / time.Minute)
	return max(m, 1)
}
