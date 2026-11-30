package web

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// These tests are generated from the server's route table, so a new route
// is covered as soon as it is added.

// routeParts splits "METHOD /path" and fills {id} with id.
func routeParts(pattern string, id int64) (method, path string) {
	method, path, _ = strings.Cut(pattern, " ")
	path = strings.ReplaceAll(path, "{$}", "")
	if path == "/static/" {
		path = "/static/css/style.css"
	}
	return method, strings.ReplaceAll(path, "{id}", strconv.FormatInt(id, 10))
}

// send makes a request with an urlencoded body (for POST) and returns the
// response with its body.
func send(t *testing.T, c *http.Client, method, target string, form url.Values, headers ...string) (*http.Response, string) {
	t.Helper()
	if method == http.MethodGet {
		return get(t, c, target)
	}
	return post(t, c, target, form, headers...)
}

func TestPublicRoutesAreExactlyTheAuthPages(t *testing.T) {
	e := newEnv(t)
	var public []string
	for _, rt := range e.server.routes() {
		if rt.public {
			public = append(public, rt.pattern)
		}
	}
	sort.Strings(public)
	want := []string{"GET /healthz", "GET /login", "GET /register", "GET /static/", "POST /login", "POST /logout", "POST /register"}
	if strings.Join(public, ",") != strings.Join(want, ",") {
		t.Fatalf("public routes %v, want %v: a new public route needs review", public, want)
	}
}

func TestEveryUserRouteRequiresLogin(t *testing.T) {
	e := newEnv(t)
	anon := e.client(t)
	token := csrfToken(t, anon, e.srv.URL+"/login")
	for _, rt := range e.server.routes() {
		if rt.public {
			continue
		}
		method, path := routeParts(rt.pattern, 1)
		resp, _ := send(t, anon, method, e.srv.URL+path, url.Values{"csrf_token": {token}})
		if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
			t.Errorf("%s as anonymous: %d %q", rt.pattern, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
}

func TestEveryStateChangingRouteRequiresCSRF(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")
	n := 0
	for _, rt := range e.server.routes() {
		method, path := routeParts(rt.pattern, 1)
		if method == http.MethodGet {
			continue
		}
		if method != http.MethodPost {
			t.Fatalf("%s: only GET and POST routes are expected; extend the CSRF tests", rt.pattern)
		}
		n++
		form := url.Values{"confirm": {"yes"}, "question": {"Why is everything failing?"}, "email": {"alice@example.com"}, "password": {password}}
		if resp, _ := send(t, c, method, e.srv.URL+path, form); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s without a token: %d", rt.pattern, resp.StatusCode)
		}
		form.Set("csrf_token", "wrong-token-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
		if resp, _ := send(t, c, method, e.srv.URL+path, form); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s with a wrong token: %d", rt.pattern, resp.StatusCode)
		}
		form.Set("csrf_token", token)
		if resp, _ := send(t, c, method, e.srv.URL+path, form, "Origin", "https://evil.example"); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s cross-origin: %d", rt.pattern, resp.StatusCode)
		}
	}
	if n < 7 {
		t.Fatalf("only %d state-changing routes found", n)
	}
	// Still logged in: none of the rejected requests logged alice out.
	if resp, _ := get(t, c, e.srv.URL+"/uploads"); resp.StatusCode != http.StatusOK {
		t.Fatalf("session lost: %d", resp.StatusCode)
	}
}

// TestTwoUserIsolationOverEveryRoute gives alice one of every resource and
// has bob request every route with alice's IDs.
func TestTwoUserIsolationOverEveryRoute(t *testing.T) {
	e := newReportEnv(t, &reportFake{})
	const secret = "alice-secret-marker"
	alice := e.withLogFile(t, "alice@example.com", secret+".jsonl", exploreLog)
	invPath := startInvestigation(t, e, alice, "Why does "+secret+" fail?")
	waitFinished(t, e, alice, invPath)
	resp, _ := generateReport(t, e, alice, invPath)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("report: %d", resp.StatusCode)
	}
	ids := map[string]int64{}
	for prefix, q := range map[string]string{
		"/uploads/":        "SELECT MIN(id) FROM log_uploads",
		"/logs/":           "SELECT MIN(id) FROM logs",
		"/investigations/": "SELECT MIN(id) FROM investigations",
		"/reports/":        "SELECT MIN(id) FROM incident_reports",
	} {
		var id int64
		if err := e.db.QueryRow(q).Scan(&id); err != nil || id == 0 {
			t.Fatalf("%s: %v", q, err)
		}
		ids[prefix] = id
	}
	counts := func() string {
		var out []string
		for _, q := range []string{"log_uploads", "logs", "investigation_turns", "incident_reports"} {
			var n int
			e.db.QueryRow("SELECT COUNT(*) FROM " + q).Scan(&n)
			out = append(out, q+"="+strconv.Itoa(n))
		}
		return strings.Join(out, " ")
	}
	before := counts()

	bob, bobToken := e.loggedIn(t, "bob@example.com")
	for _, rt := range e.server.routes() {
		_, p, _ := strings.Cut(rt.pattern, " ")
		if rt.public || !strings.Contains(p, "{id}") {
			continue
		}
		var id int64
		for prefix, v := range ids {
			if strings.HasPrefix(p, prefix) {
				id = v
			}
		}
		if id == 0 {
			t.Fatalf("%s: unknown resource; add it to this test", rt.pattern)
		}
		method, path := routeParts(rt.pattern, id)
		form := url.Values{"csrf_token": {bobToken}, "confirm": {"yes"}, "question": {"Show me everything please"}}
		resp, body := send(t, bob, method, e.srv.URL+path, form)
		if resp.StatusCode != http.StatusNotFound || strings.Contains(body, secret) {
			t.Errorf("bob %s %s: %d (leak=%v)", method, path, resp.StatusCode, strings.Contains(body, secret))
		}
		// The owner can reach the same route (so the 404 above is isolation,
		// not a broken route). POSTs are skipped: they would change data.
		if method == http.MethodGet {
			if resp, _ := get(t, alice, e.srv.URL+path); resp.StatusCode != http.StatusOK {
				t.Errorf("alice %s: %d", path, resp.StatusCode)
			}
		}
	}
	// Lists and pages without an {id} show bob none of alice's data.
	for _, rt := range e.server.routes() {
		method, path := routeParts(rt.pattern, 0)
		if rt.public || method != http.MethodGet || strings.Contains(rt.pattern, "{id}") {
			continue
		}
		resp, body := get(t, bob, e.srv.URL+path+"?q="+secret)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("bob %s: %d", path, resp.StatusCode)
		}
		if strings.Contains(body, secret) && !strings.Contains(body, `value="`+secret+`"`) {
			t.Errorf("bob sees alice's data on %s", path)
		}
	}
	if after := counts(); after != before {
		t.Fatalf("bob's requests changed data: %s -> %s", before, after)
	}
}

// TestSecurityHeadersOnEveryResponse checks every GET route plus error,
// static, JSON and download responses.
func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	e := newReportEnv(t, &reportFake{})
	alice := e.withLogFile(t, "alice@example.com", "a.jsonl", exploreLog)
	invPath := startInvestigation(t, e, alice, "Why are payments failing?")
	waitFinished(t, e, alice, invPath)
	generateReport(t, e, alice, invPath)
	var paths []string
	for _, rt := range e.server.routes() {
		method, path := routeParts(rt.pattern, 1)
		if method == http.MethodGet {
			paths = append(paths, path)
		}
	}
	paths = append(paths, "/no-such-page", "/static/js/vendor/chart.umd.min.js", "/static/missing.css", "/logs/999999", "/logs?start=bad")
	check := func(who string, c *http.Client, p string) {
		resp, _ := get(t, c, e.srv.URL+p)
		h := resp.Header
		if !strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("X-Frame-Options") != "DENY" || h.Get("Referrer-Policy") == "" || h.Get("Cross-Origin-Opener-Policy") != "same-origin" {
			t.Errorf("%s %s (%d): missing security headers %v", who, p, resp.StatusCode, h)
		}
		if strings.HasPrefix(h.Get("Content-Type"), "text/html") && !strings.Contains(h.Get("Content-Type"), "charset=utf-8") {
			t.Errorf("%s %s: content type %q", who, p, h.Get("Content-Type"))
		}
	}
	anon := e.client(t)
	for _, p := range paths {
		check("alice", alice, p)
		check("anonymous", anon, p)
	}
	// POST error responses too.
	resp, _ := post(t, alice, e.srv.URL+"/investigations", url.Values{})
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("403 response: %d %v", resp.StatusCode, resp.Header)
	}
}
