package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"logsense/internal/ai"
	"logsense/internal/incident"
	"logsense/internal/investigation"
	"logsense/internal/logstore"
	"logsense/internal/tools"
)

// reportFake investigates like webFake and, for report requests, writes a
// report citing the first verified entry, an invented entry and some markup.
type reportFake struct{ webFake }

var evidenceIDRe = regexp.MustCompile(`"verified_evidence":\[\{"id":(\d+)`)

func (f *reportFake) Send(ctx context.Context, req ai.Request) (ai.Response, error) {
	if len(req.OutputSchema) == 0 {
		return f.webFake.Send(ctx, req)
	}
	id := "0"
	if m := evidenceIDRe.FindStringSubmatch(req.Messages[0].Blocks[0].Text); m != nil {
		id = m[1]
	}
	report := fmt.Sprintf(`{"title":"DB <script>alert('t')</script> outage","executive_summary":"Timeouts [log:%[1]s] and [log:555555].",
	 "affected_services":[{"name":"payment-service","impact":"timeouts"},{"name":"made-up-service","impact":"?"}],
	 "time_period":{"start":"2000-01-01T00:00:00Z","end":"2000-01-01T01:00:00Z","description":"x"},
	 "log_evidence":[{"log_id":%[1]s,"description":"the <b>timeout</b>"},{"log_id":555555,"description":"invented"}],
	 "error_patterns":[{"pattern":"database timeout","services":["payment-service"],"description":"repeated"}],
	 "root_cause":{"summary":"Pool exhaustion","evidence_level":"possible","evidence_log_ids":[%[1]s],"reasoning":"warn then error"},
	 "impact":{"operational":"payments failed","business":"unknown"},
	 "remediation":[{"step":"Raise the pool size","priority":"immediate"}],"confidence":"low"}`, id)
	return ai.Response{StopReason: ai.StopEndTurn, Blocks: []ai.Block{ai.TextBlock(report)}}, nil
}

// newReportEnv builds a server whose investigations and reports use p (nil:
// AI not configured).
func newReportEnv(t *testing.T, p ai.Provider) *testEnv {
	return newEnvOpts(t, envOptions{
		investigations: func(db *sql.DB, logs *logstore.Store) *investigation.Service {
			var engine *investigation.Engine
			if p != nil {
				engine = investigation.NewEngine(p, tools.New(logs, nil), investigation.EngineConfig{MaxToolCalls: 5})
			}
			svc := investigation.NewService(investigation.ServiceOptions{Engine: engine, Store: investigation.NewSQLStore(db), Timeout: time.Minute})
			t.Cleanup(func() { svc.Shutdown(context.Background()) })
			return svc
		},
		reports: func(db *sql.DB, logs *logstore.Store, inv *investigation.Service) *incident.Generator {
			return incident.NewGenerator(incident.GeneratorOptions{Provider: p, Investigations: inv, Logs: logs,
				Store: incident.NewStore(db), Timeout: time.Minute})
		},
	})
}

var reportLoc = regexp.MustCompile(`^/reports/(\d+)$`)

// generateReport posts the generate form of an investigation page.
func generateReport(t *testing.T, e *testEnv, c *http.Client, invPath string) (*http.Response, string) {
	t.Helper()
	token := csrfToken(t, c, e.srv.URL+invPath)
	return post(t, c, e.srv.URL+invPath+"/reports", url.Values{"csrf_token": {token}})
}

func TestIncidentReportFlow(t *testing.T) {
	e := newReportEnv(t, &reportFake{})
	alice := e.withLogs(t, "alice@example.com", exploreLog)
	invPath := startInvestigation(t, e, alice, "Why are payments failing?")
	body := waitFinished(t, e, alice, invPath)
	if !strings.Contains(body, "Generate incident report") || !strings.Contains(body, `action="`+invPath+`/reports"`) {
		t.Fatalf("no generate button: %.2000s", body)
	}

	// CSRF is required.
	if resp, _ := post(t, alice, e.srv.URL+invPath+"/reports", url.Values{}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no token: %d", resp.StatusCode)
	}

	resp, body := generateReport(t, e, alice, invPath)
	if resp.StatusCode != http.StatusSeeOther || !reportLoc.MatchString(resp.Header.Get("Location")) {
		t.Fatalf("generate: %d %q %.500s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	repPath := resp.Header.Get("Location")
	resp, body = get(t, alice, e.srv.URL+repPath)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report page: %d", resp.StatusCode)
	}
	for _, want := range []string{"Executive summary", "Affected services", "Incident time period", "Relevant log evidence",
		"Error patterns", "Likely root cause", "Operational impact", "Business impact", "Recommended remediation",
		"Validation warnings", "made-up-service", "Removed log 555555", "outside the evidence time range",
		"log 555555 (unknown)", "DB &lt;script&gt;alert(", "the &lt;b&gt;timeout&lt;/b&gt;", "Download Markdown", "Possible"} {
		if !strings.Contains(body, want) {
			t.Errorf("report page missing %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(") || strings.Contains(body, `href="/logs/555555"`) {
		t.Fatal("unsafe report output")
	}
	m := regexp.MustCompile(`<a class="cite" href="/logs/(\d+)">`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no evidence link")
	}

	// Listed in the reports page and on the investigation.
	if _, list := get(t, alice, e.srv.URL+"/reports"); !strings.Contains(list, `href="`+repPath+`"`) || !strings.Contains(list, "Incident reports") {
		t.Fatal("reports list missing the report")
	}
	if _, inv := get(t, alice, e.srv.URL+invPath); !strings.Contains(inv, `href="`+repPath+`"`) || !strings.Contains(inv, "Regenerate incident report") {
		t.Fatal("investigation page missing the report")
	}

	// Markdown and JSON downloads.
	resp, md := get(t, alice, e.srv.URL+repPath+"/report.md")
	cd := resp.Header.Get("Content-Disposition")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/markdown; charset=utf-8" ||
		!regexp.MustCompile(`^attachment; filename="incident-report-\d+-db-script-alert-t-script-outage\.md"$`).MatchString(cd) ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(md, "## Likely root cause") ||
		!strings.Contains(md, "- log "+m[1]+": the &lt;b&gt;timeout&lt;/b&gt;") || strings.Contains(md, "<script>") {
		t.Fatalf("markdown: %d %q %q\n%s", resp.StatusCode, resp.Header.Get("Content-Type"), cd, md)
	}
	resp, js := get(t, alice, e.srv.URL+repPath+"/report.json")
	var parsed struct {
		Report   incident.Report `json:"report"`
		Warnings []string        `json:"validation_warnings"`
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") ||
		!strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") || json.Unmarshal([]byte(js), &parsed) != nil ||
		len(parsed.Report.LogEvidence) != 1 || len(parsed.Warnings) == 0 {
		t.Fatalf("json: %d %s", resp.StatusCode, js)
	}

	// Another user: 404 everywhere, cannot generate on alice's investigation.
	bob, _ := e.loggedIn(t, "bob@example.com")
	for _, p := range []string{repPath, repPath + "/report.md", repPath + "/report.json"} {
		if resp, _ := get(t, bob, e.srv.URL+p); resp.StatusCode != http.StatusNotFound {
			t.Errorf("bob %s: %d", p, resp.StatusCode)
		}
	}
	token := csrfToken(t, bob, e.srv.URL+"/reports")
	if resp, _ := post(t, bob, e.srv.URL+invPath+"/reports", url.Values{"csrf_token": {token}}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob generate: %d", resp.StatusCode)
	}
	if _, list := get(t, bob, e.srv.URL+"/reports"); strings.Contains(list, repPath) || !strings.Contains(list, "No incident reports yet") {
		t.Fatal("bob sees alice's reports")
	}

	// Regenerate up to the cap, then the form disappears and POST is refused.
	for i := 1; i < incident.MaxReportsPerInvestigation; i++ {
		if resp, _ := generateReport(t, e, alice, invPath); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("regenerate %d: %d", i, resp.StatusCode)
		}
	}
	_, inv := get(t, alice, e.srv.URL+invPath)
	if strings.Contains(inv, "Regenerate incident report") || !strings.Contains(inv, "reached its limit of 3 reports") {
		t.Fatal("cap not shown")
	}
	if resp, body := generateReport(t, e, alice, invPath); resp.StatusCode != http.StatusConflict || !strings.Contains(body, "already has 3 reports") {
		t.Fatalf("over cap: %d", resp.StatusCode)
	}
	for _, bad := range []string{"/reports/abc", "/reports/0", "/reports/99999", "/reports/99999/report.md"} {
		if resp, _ := get(t, alice, e.srv.URL+bad); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", bad, resp.StatusCode)
		}
	}
}

func TestIncidentReportsWithoutAI(t *testing.T) {
	e := newReportEnv(t, nil)
	c, _ := e.loggedIn(t, "alice@example.com")
	resp, body := get(t, c, e.srv.URL+"/reports")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "AI is not configured") || !strings.Contains(body, `href="/reports"`) {
		t.Fatalf("reports page: %d", resp.StatusCode)
	}
	// An investigation stored before the key was removed can be viewed, but
	// no report can be generated from it.
	u, err := e.auth.Authenticate(context.Background(), "alice@example.com", password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO investigations (id, user_id, question, status, result, model, created_at, completed_at)
		VALUES (7, ?, 'Why?', 'completed', '## Summary\nx', 'fake/m', '2026-11-20T10:00:00.000000Z', '2026-11-20T10:01:00.000000Z')`, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO investigation_turns (investigation_id, turn_number, question, status, result, created_at, completed_at)
		VALUES (7, 1, 'Why?', 'completed', '## Summary\nx', '2026-11-20T10:00:00.000000Z', '2026-11-20T10:01:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	_, body = get(t, c, e.srv.URL+"/investigations/7")
	if strings.Contains(body, "Generate incident report") || !strings.Contains(body, "incident reports cannot be generated") {
		t.Fatalf("investigation page offers reports without AI: %.3000s", body)
	}
	resp, body = generateReport(t, e, c, "/investigations/7")
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "AI is not configured") {
		t.Fatalf("generate without AI: %d", resp.StatusCode)
	}
}
