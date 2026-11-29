package web

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"logsense/internal/ingest"
)

// loadSampleFiles ingests samples/ for the user with a fixed clock, so the
// syslog lines (which have no year) always land in 2026.
func (e *testEnv) loadSampleFiles(t *testing.T, email string) {
	t.Helper()
	u, err := e.auth.Authenticate(context.Background(), email, password)
	if err != nil {
		t.Fatal(err)
	}
	ing := ingest.NewIngester(e.logs, ingest.Options{Now: func() time.Time { return time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC) }})
	for _, name := range []string{"api-gateway.log", "database-host.log", "services.jsonl"} {
		f, err := os.Open(filepath.Join("..", "..", "samples", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ing.Ingest(context.Background(), u.ID, name, f); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
}

var chartJSONRe = regexp.MustCompile(`(?s)<script type="application/json" id="([a-z-]+)">(.*?)</script>`)

func chartJSON(t *testing.T, body, id string) chartData {
	t.Helper()
	for _, m := range chartJSONRe.FindAllStringSubmatch(body, -1) {
		if m[1] == id {
			var d chartData
			if err := json.Unmarshal([]byte(m[2]), &d); err != nil {
				t.Fatalf("%s: invalid JSON: %v\n%s", id, err, m[2])
			}
			return d
		}
	}
	t.Fatalf("chart data %s not found", id)
	return chartData{}
}

func sum(vs []int64) int64 {
	var n int64
	for _, v := range vs {
		n += v
	}
	return n
}

func TestDashboardWithSamples(t *testing.T) {
	e := newEnv(t)
	c, _ := e.loggedIn(t, "alice@example.com")
	e.loadSampleFiles(t, "alice@example.com")

	resp, body := get(t, c, e.srv.URL+"/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard: %d", resp.StatusCode)
	}
	for _, want := range []string{
		`<div class="stat-value">474</div>`, // all entries, including 2 undated
		`<div class="stat-value">64</div>`,  // ERROR + FATAL
		"including 1 fatal",
		`<div class="stat-value">43</div>`, // warnings
		"2 entries have no timestamp",
		"database-service", "22.2%", // 16 of 72 entries
		"query timeout after &lt;n&gt;ms table=payments",
		"notification worker crashed: retry queue overflow (10000 messages)",
		"20 Nov 2026 09:00:15 – 20 Nov 2026 10:00:12 UTC",
		`src="/static/js/vendor/chart.umd.min.js"`, `src="/static/js/charts.js"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}

	errs := chartJSON(t, body, "error-chart-data")
	if len(errs.Labels) != 61 || len(errs.Values) != 61 || len(errs.Links) != 61 || sum(errs.Values) != 64 || errs.Horizontal {
		t.Fatalf("error chart: %d labels, sum %d", len(errs.Labels), sum(errs.Values))
	}
	if errs.Labels[26] != "09:26" || errs.Values[26] != 11 {
		t.Fatalf("peak bucket: %s=%d", errs.Labels[26], errs.Values[26])
	}
	// The bar's link opens exactly that bucket's errors in the explorer.
	resp, explorer := get(t, c, e.srv.URL+errs.Links[26])
	if resp.StatusCode != http.StatusOK || !strings.Contains(explorer, "11 matching entries") {
		t.Fatalf("bucket link %s: %d", errs.Links[26], resp.StatusCode)
	}

	svc := chartJSON(t, body, "service-chart-data")
	if !svc.Horizontal || svc.Labels[0] != "database-service" || svc.Values[0] != 16 || sum(svc.Values) != 64 {
		t.Fatalf("service chart %+v", svc)
	}
	for _, l := range append(errs.Links, svc.Links...) {
		if !strings.HasPrefix(l, "/logs?") {
			t.Fatalf("chart link %q is not an explorer link", l)
		}
	}
	resp, explorer = get(t, c, e.srv.URL+svc.Links[0])
	if resp.StatusCode != http.StatusOK || !strings.Contains(explorer, "16 matching entries") {
		t.Fatalf("service link %s", svc.Links[0])
	}
}

func TestDashboardTimeRanges(t *testing.T) {
	e := newEnv(t)
	c, _ := e.loggedIn(t, "alice@example.com")
	e.loadSampleFiles(t, "alice@example.com")

	// Custom range over the database incident.
	_, body := get(t, c, e.srv.URL+"/?range=custom&start=2026-11-20T09:20&end=2026-11-20T09:30")
	if !strings.Contains(body, `<div class="stat-value">45</div>`) || strings.Contains(body, "notification-service") {
		t.Fatal("custom range not applied to stats and rankings")
	}
	if strings.Contains(body, "no timestamp") {
		t.Fatal("undated note shown although a time range excludes them")
	}
	errs := chartJSON(t, body, "error-chart-data")
	if len(errs.Labels) != 10 || sum(errs.Values) != 45 {
		t.Fatalf("custom range chart: %d buckets, sum %d", len(errs.Labels), sum(errs.Values))
	}

	// "Last hour of data" counts back from the newest entry (10:00:11.649).
	_, body = get(t, c, e.srv.URL+"/?range=1h")
	if !strings.Contains(body, "20 Nov 2026 09:00:12 – 20 Nov 2026 10:00:12 UTC") ||
		!strings.Contains(body, `<div class="stat-value">472</div>`) {
		t.Fatal("1h preset not anchored to the newest entry")
	}
	if !strings.Contains(body, `<option value="1h" selected>`) {
		t.Fatal("selected preset not shown")
	}

	for query, msg := range map[string]string{
		"range=custom&start=nope":                                  "not a valid time",
		"range=custom&start=2026-11-20T10:00&end=2026-11-20T09:00": "must be before",
		"range=forever": "unknown time range",
	} {
		resp, body := get(t, c, e.srv.URL+"/?"+query)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, msg) ||
			!strings.Contains(body, `<div class="stat-value">474</div>`) {
			t.Errorf("%q: status %d, missing %q or the all-data fallback", query, resp.StatusCode, msg)
		}
	}
}

func TestDashboardEscapesChartData(t *testing.T) {
	e := newEnv(t)
	hostile := `</script><script>alert(1)</script>`
	content := `{"time":"2026-11-20T09:00:00Z","level":"error","service":"` + strings.ReplaceAll(hostile, `"`, `\"`) + `","msg":"boom <img src=x onerror=alert(2)>"}` + "\n" +
		`{"time":"2026-11-20T09:01:00Z","level":"error","service":"api","msg":"boom"}` + "\n"
	c := e.withLogs(t, "alice@example.com", content)
	_, body := get(t, c, e.srv.URL+"/")
	if strings.Contains(body, "<script>alert(1)</script>") || strings.Contains(body, "<img src=x") {
		t.Fatal("hostile log content rendered as markup")
	}
	// The script block holds only JSON with < > escaped, and decodes back.
	svc := chartJSON(t, body, "service-chart-data")
	found := false
	for _, l := range svc.Labels {
		found = found || l == hostile
	}
	if !found {
		t.Fatalf("service label not preserved as data: %q", svc.Labels)
	}
	if !strings.Contains(html.UnescapeString(body), `</script>`) {
		t.Fatal("JSON in the page does not escape </script>")
	}
}

func TestDashboardIsolationAndEmptyState(t *testing.T) {
	e := newEnv(t)
	e.withLogs(t, "alice@example.com", exploreLog)
	bob, _ := e.loggedIn(t, "bob@example.com")
	_, body := get(t, bob, e.srv.URL+"/")
	if !strings.Contains(body, "No log data yet") || strings.Contains(body, "chart.umd.min.js") || strings.Contains(body, "worker") {
		t.Fatal("bob's dashboard is not empty or loads charts")
	}
}

func TestChartAssetsServed(t *testing.T) {
	e := newEnv(t)
	c := e.client(t)
	for _, path := range []string{"/static/js/vendor/chart.umd.min.js", "/static/js/charts.js"} {
		resp, body := get(t, c, e.srv.URL+path)
		if resp.StatusCode != http.StatusOK || len(body) < 1000 && !strings.Contains(body, "Chart") {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
}
