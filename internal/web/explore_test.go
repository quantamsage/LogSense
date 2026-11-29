package web

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// exploreLog has several services, levels and hostile content.
const exploreLog = `{"time":"2026-11-20T09:00:00Z","level":"info","service":"api","component":"http","msg":"GET /health 200"}
{"time":"2026-11-20T09:01:00Z","level":"warn","service":"db","component":"pool","msg":"pool 90% used"}
{"time":"2026-11-20T09:02:00Z","level":"error","service":"db","component":"query","msg":"query timeout after 3000ms"}
{"time":"2026-11-20T09:03:00Z","level":"error","service":"api","component":"http","msg":"POST /pay 500 </script><script>alert(1)</script>","request_id":"req-77"}
{"time":"2026-11-20T09:04:00Z","level":"fatal","service":"worker","msg":"out of memory <b>bold</b>"}
`

var logLinkRe = regexp.MustCompile(`href="/logs/(\d+)"`)

func (e *testEnv) withLogs(t *testing.T, email, content string) *http.Client {
	t.Helper()
	return e.withLogFile(t, email, "app.jsonl", content)
}

func (e *testEnv) withLogFile(t *testing.T, email, filename, content string) *http.Client {
	t.Helper()
	c, token := e.loggedIn(t, email)
	resp, _ := e.upload(t, c, content, uploadOpts{token: token, filename: filename})
	uploadID(t, resp)
	return c
}

func explore(t *testing.T, e *testEnv, c *http.Client, query string) (int, string) {
	t.Helper()
	resp, body := get(t, c, e.srv.URL+"/logs?"+query)
	return resp.StatusCode, body
}

func TestExplorerFilters(t *testing.T) {
	e := newEnv(t)
	c := e.withLogs(t, "alice@example.com", exploreLog)

	cases := []struct {
		query string
		want  []string // messages that must appear
		not   []string // messages that must not
	}{
		{"", []string{"GET /health 200", "pool 90% used", "out of memory"}, nil},
		{"q=timeout", []string{"query timeout after 3000ms"}, []string{"GET /health"}},
		{"q=req-77", []string{"POST /pay 500"}, []string{"query timeout"}}, // raw-line search
		{"level=ERROR&level=FATAL", []string{"query timeout", "POST /pay", "out of memory"}, []string{"pool 90%"}},
		{"level=ERROR&service=db", []string{"query timeout"}, []string{"POST /pay"}},
		{"component=http&q=500", []string{"POST /pay"}, []string{"GET /health"}},
		{"start=2026-11-20T09:01&end=2026-11-20T09:03", []string{"pool 90% used", "query timeout"}, []string{"POST /pay", "GET /health"}},
		{"q=%25", []string{"pool 90% used"}, []string{"GET /health"}},
	}
	for _, tc := range cases {
		status, body := explore(t, e, c, tc.query)
		if status != http.StatusOK {
			t.Errorf("%q: status %d", tc.query, status)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(body, w) {
				t.Errorf("%q: missing %q", tc.query, w)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(body, n) {
				t.Errorf("%q: unexpectedly contains %q", tc.query, n)
			}
		}
	}

	// Filters are echoed back into the form (shareable URLs).
	_, body := explore(t, e, c, "q=timeout&service=db&level=ERROR&order=asc")
	for _, want := range []string{`value="timeout"`, `value="db" selected`, `value="ERROR" checked`, `value="asc" selected`, "1 matching entry"} {
		if !strings.Contains(body, want) {
			t.Errorf("form state missing %q", want)
		}
	}
}

func TestExplorerInvalidFilters(t *testing.T) {
	e := newEnv(t)
	c := e.withLogs(t, "alice@example.com", exploreLog)
	for query, msg := range map[string]string{
		"level=LOUD":      "unknown level",
		"start=yesterday": "not a valid time",
		"start=2026-11-20T10:00&end=2026-11-20T09:00": "must be before",
		"upload=abc":                    "upload must be chosen",
		"after=garbage":                 "invalid page position",
		"q=" + strings.Repeat("x", 201): "at most 200",
	} {
		status, body := explore(t, e, c, query)
		if status != http.StatusBadRequest || !strings.Contains(body, msg) {
			t.Errorf("%q: status %d, missing %q", query, status, msg)
		}
	}
}

func TestExplorerInjectionAttemptsAreHarmless(t *testing.T) {
	e := newEnv(t)
	c := e.withLogs(t, "alice@example.com", exploreLog)
	for _, attack := range []string{"' OR '1'='1", "x'); DROP TABLE logs; --", `" OR 1=1 --`, "1 UNION SELECT password_hash FROM users"} {
		for _, param := range []string{"q", "service", "component"} {
			status, body := explore(t, e, c, param+"="+url.QueryEscape(attack))
			if status != http.StatusOK || !strings.Contains(body, "0 matching entries") {
				t.Errorf("%s=%q: status %d", param, attack, status)
			}
			if strings.Contains(body, "$2a$") {
				t.Fatal("password hash leaked")
			}
		}
	}
	if _, body := explore(t, e, c, ""); !strings.Contains(body, "5 matching entries") {
		t.Fatal("logs changed after injection attempts")
	}
}

func TestExplorerPagination(t *testing.T) {
	e := newEnv(t)
	var b strings.Builder
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&b, "2026-11-20T09:%02d:%02dZ INFO [api] request number %03d\n", i/60, i%60, i)
	}
	c := e.withLogFile(t, "alice@example.com", "app.log", b.String())

	seen := map[string]bool{}
	next := "/logs?service=api"
	pages := 0
	for next != "" {
		resp, body := get(t, c, e.srv.URL+strings.ReplaceAll(next, "&amp;", "&"))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("page %d: %d", pages, resp.StatusCode)
		}
		pages++
		for _, m := range regexp.MustCompile(`request number (\d{3})`).FindAllStringSubmatch(body, -1) {
			if seen[m[1]] {
				t.Fatalf("entry %s shown twice", m[1])
			}
			seen[m[1]] = true
		}
		if pages > 1 && !strings.Contains(body, `rel="prev"`) {
			t.Fatal("no link back from a later page")
		}
		next = ""
		if m := regexp.MustCompile(`href="([^"]+)" rel="next"`).FindStringSubmatch(body); m != nil {
			next = m[1]
			if !strings.Contains(next, "service=api") {
				t.Fatalf("next link drops the filter: %s", next)
			}
		}
	}
	if len(seen) != 120 || pages != 3 {
		t.Fatalf("%d entries over %d pages", len(seen), pages)
	}
}

func TestLogDetail(t *testing.T) {
	e := newEnv(t)
	c := e.withLogs(t, "alice@example.com", exploreLog)
	_, list := explore(t, e, c, "q=req-77")
	m := logLinkRe.FindStringSubmatch(list)
	if m == nil {
		t.Fatal("no link to the entry")
	}
	resp, body := get(t, c, e.srv.URL+"/logs/"+m[1])
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail: %d", resp.StatusCode)
	}
	for _, want := range []string{"app.jsonl", "2026-11-20 09:03:00.000", "api", "http", `&#34;request_id&#34;:&#34;req-77&#34;`,
		"query timeout after 3000ms", "out of memory", "this entry"} {
		if !strings.Contains(body, want) {
			t.Errorf("detail missing %q", want)
		}
	}
	// Same-service context hides other services.
	_, body = get(t, c, e.srv.URL+"/logs/"+m[1]+"?context=service")
	if strings.Contains(body, "query timeout after 3000ms") || !strings.Contains(body, "GET /health 200") {
		t.Fatal("same-service context shows other services")
	}
}

func TestLogContentIsEscaped(t *testing.T) {
	e := newEnv(t)
	c := e.withLogs(t, "alice@example.com", exploreLog)
	_, list := explore(t, e, c, "")
	m := logLinkRe.FindAllStringSubmatch(list, -1)
	pages := []string{list}
	for _, link := range m {
		_, body := get(t, c, e.srv.URL+"/logs/"+link[1])
		pages = append(pages, body)
	}
	for _, body := range pages {
		if strings.Contains(body, "<script>alert(1)</script>") || strings.Contains(body, "<b>bold</b>") {
			t.Fatal("log content rendered as HTML")
		}
	}
	if !strings.Contains(list, "&lt;/script&gt;&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatal("escaped content missing")
	}
}

func TestExplorerIsOwnerOnly(t *testing.T) {
	e := newEnv(t)
	alice := e.withLogs(t, "alice@example.com", exploreLog)
	bob, _ := e.loggedIn(t, "bob@example.com")

	_, list := explore(t, e, alice, "")
	id := logLinkRe.FindStringSubmatch(list)[1]
	if r, _ := get(t, bob, e.srv.URL+"/logs/"+id); r.StatusCode != http.StatusNotFound {
		t.Fatalf("bob opened alice's entry: %d", r.StatusCode)
	}
	if _, body := explore(t, e, bob, "q=timeout"); !strings.Contains(body, "0 matching entries") || strings.Contains(body, "query timeout") {
		t.Fatal("bob's explorer shows alice's logs")
	}
	if _, body := explore(t, e, bob, ""); strings.Contains(body, `value="worker"`) {
		t.Fatal("bob sees alice's service names")
	}
	for _, path := range []string{"/logs/abc", "/logs/0", "/logs/999999"} {
		if r, _ := get(t, alice, e.srv.URL+path); r.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", path, r.StatusCode)
		}
	}
	anon := e.client(t)
	if r, _ := get(t, anon, e.srv.URL+"/logs"); r.StatusCode != http.StatusSeeOther {
		t.Fatalf("anonymous explorer: %d", r.StatusCode)
	}
}
