package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"logsense/internal/ai"
)

func getStatus(t *testing.T, c *http.Client, url string) (*http.Response, statusResponse, string) {
	t.Helper()
	resp, body := get(t, c, url)
	var s statusResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &s); err != nil {
			t.Fatalf("status JSON: %v %.300s", err, body)
		}
	}
	return resp, s, body
}

func TestInvestigationStatusEndpoint(t *testing.T) {
	gate := make(chan struct{})
	e := newInvEnv(t, &webFake{gate: gate})
	alice := e.withLogs(t, "alice@example.com", exploreLog)
	path := startInvestigation(t, e, alice, "Why <b>errors</b>?")

	resp, st, _ := getStatus(t, alice, e.srv.URL+path+"/status")
	if resp.StatusCode != http.StatusOK || !st.Running || st.Status != "running" || len(st.Turns) != 1 || len(st.Turns[0].Steps) != 0 {
		t.Fatalf("running status: %d %+v", resp.StatusCode, st)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("headers: %q %q", ct, resp.Header.Get("Cache-Control"))
	}
	close(gate)
	var body string
	for i := 0; i < 500; i++ {
		resp, st, body = getStatus(t, alice, e.srv.URL+path+"/status")
		if !st.Running {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st.Status != "completed" || st.ToolCallCount != 1 || len(st.Turns) != 1 || st.Turns[0].Number != 1 ||
		st.Turns[0].Question != "Why <b>errors</b>?" || len(st.Turns[0].Steps) != 1 {
		t.Fatalf("finished status %+v", st)
	}
	s := st.Turns[0].Steps[0]
	if s.Seq != 1 || s.Tool != "search_logs" || s.State != "ok" || !strings.HasPrefix(s.Label, "Searched ERROR logs: ") {
		t.Fatalf("step %+v", s)
	}
	// Strings are JSON-escaped, so the response cannot carry live markup.
	if strings.Contains(body, "<b>") || !strings.Contains(body, "\\u003cb\\u003e") {
		t.Fatalf("question not escaped: %s", body)
	}

	// Owner only: other users and bad IDs get a JSON 404; anonymous users
	// are sent to log in.
	bob, _ := e.loggedIn(t, "bob@example.com")
	for _, u := range []string{path + "/status", "/investigations/99999/status", "/investigations/abc/status", "/investigations/0/status"} {
		c := alice
		if u == path+"/status" {
			c = bob
		}
		resp, body := get(t, c, e.srv.URL+u)
		if resp.StatusCode != http.StatusNotFound || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") || strings.Contains(body, "errors") {
			t.Errorf("%s: %d %s", u, resp.StatusCode, body)
		}
	}
	if resp, _ := get(t, e.client(t), e.srv.URL+path+"/status"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
}

func TestFollowUpWorkspaceFlow(t *testing.T) {
	e := newInvEnv(t, &webFake{})
	alice := e.withLogs(t, "alice@example.com", exploreLog)

	// A starter chip starts an investigation without typing.
	token := csrfToken(t, alice, e.srv.URL+"/investigate")
	if _, page := get(t, alice, e.srv.URL+"/investigate"); !strings.Contains(page, `name="starter"`) || !strings.Contains(page, "HTTP 500 errors") {
		t.Fatal("starter chips missing")
	}
	resp, _ := post(t, alice, e.srv.URL+"/investigations", url.Values{"question": {""}, "starter": {"Why is my application returning so many HTTP 500 errors?"}, "csrf_token": {token}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("starter: %d", resp.StatusCode)
	}
	path := resp.Header.Get("Location")
	body := waitFinished(t, e, alice, path)
	for _, want := range []string{"Investigation steps", "Searched ERROR logs: ", `<details class="trace-details">`, `action="` + path + `/follow-ups"`, "Ask follow-up"} {
		if !strings.Contains(body, want) {
			t.Errorf("workspace missing %q", want)
		}
	}
	if strings.Contains(body, `<details class="trace-details" open`) {
		t.Error("trace should be collapsed by default")
	}

	fu := e.srv.URL + path + "/follow-ups"
	token = csrfToken(t, alice, e.srv.URL+path)
	// CSRF, validation and ownership.
	if resp, _ := post(t, alice, fu, url.Values{"question": {"What happened before?"}}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("follow-up without token: %d", resp.StatusCode)
	}
	if resp, body := post(t, alice, fu, url.Values{"question": {"why"}, "csrf_token": {token}}); resp.StatusCode != http.StatusBadRequest ||
		!strings.Contains(body, "at least 5 characters") || !strings.Contains(body, ">why</textarea>") {
		t.Fatalf("short follow-up: %d", resp.StatusCode)
	}
	bob, _ := e.loggedIn(t, "bob@example.com")
	bobToken := csrfToken(t, bob, e.srv.URL+"/investigate")
	if resp, _ := post(t, bob, fu, url.Values{"question": {"Can I see this?"}, "csrf_token": {bobToken}}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob follow-up: %d", resp.StatusCode)
	}

	resp, _ = post(t, alice, fu, url.Values{"question": {"What happened <i>before</i> that?"}, "csrf_token": {token}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != path+"#turn-2" {
		t.Fatalf("follow-up: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	body = waitFinished(t, e, alice, path)
	for _, want := range []string{`id="turn-1"`, `id="turn-2"`, "Follow-up 1", "What happened &lt;i&gt;before&lt;/i&gt; that?", "2 questions"} {
		if !strings.Contains(body, want) {
			t.Errorf("thread missing %q", want)
		}
	}
	if strings.Count(body, `class="step step-ok"`) != 2 {
		t.Errorf("expected one step per turn")
	}

	// History: search covers follow-up questions; status filter; owner only.
	if _, hist := get(t, alice, e.srv.URL+"/investigations?q=%3Ci%3Ebefore"); !strings.Contains(hist, path) {
		t.Fatal("search by follow-up text")
	}
	if _, hist := get(t, alice, e.srv.URL+"/investigations?q=nothing+matches"); strings.Contains(hist, path) || !strings.Contains(hist, "No matching investigations") {
		t.Fatal("search should exclude")
	}
	if _, hist := get(t, alice, e.srv.URL+"/investigations?status=failed"); strings.Contains(hist, path) {
		t.Fatal("status filter")
	}
	if _, hist := get(t, alice, e.srv.URL+"/investigations?status=completed&q=500"); !strings.Contains(hist, path) || !strings.Contains(hist, `value="completed" selected`) {
		t.Fatal("combined filter")
	}
	if _, hist := get(t, bob, e.srv.URL+"/investigations?q=500"); strings.Contains(hist, path) {
		t.Fatal("bob sees alice's investigation")
	}
}

// TestEvidencePanel: the entries the tool returned are listed under their
// tool call with links, the cited one is highlighted, and hostile log text
// is escaped.
func TestEvidencePanel(t *testing.T) {
	e := newInvEnv(t, &webFake{})
	alice := e.withLogs(t, "alice@example.com", exploreLog)
	path := startInvestigation(t, e, alice, "Why are requests failing?")
	body := waitFinished(t, e, alice, path)

	for _, want := range []string{"Evidence retrieved", "2 log entries returned by 1 tool call; 1 cited in the analysis",
		`<details class="evidence-group" open>`, "Searched ERROR logs: 2 matches", `class="evidence-row is-cited"`,
		"POST /pay 500 &lt;/script&gt;&lt;script&gt;alert(1)&lt;/script&gt;", "query timeout after 3000ms",
		`<span class="sev sev-ERROR">ERROR</span>`, `<span class="tag">db</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("evidence panel missing %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)") || strings.Contains(body, "<b>bold</b>") {
		t.Fatal("hostile log content rendered as markup")
	}
	if n := strings.Count(body, `class="evidence-row is-cited"`); n != 1 {
		t.Fatalf("%d cited rows", n)
	}
	// Every evidence row links to the user's own entry, which opens.
	m := regexp.MustCompile(`<li class="evidence-row[^"]*">\s*<a class="cite" href="(/logs/\d+)">`).FindAllStringSubmatch(body, -1)
	if len(m) != 2 {
		t.Fatalf("%d evidence links", len(m))
	}
	for _, x := range m {
		if resp, _ := get(t, alice, e.srv.URL+x[1]); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", x[1], resp.StatusCode)
		}
	}
}

// claimFake searches, then answers with statements the claim checks flag,
// including hostile markup.
type claimFake struct{}

func (claimFake) Name() string  { return "fake" }
func (claimFake) Model() string { return "claims-1" }
func (claimFake) Send(_ context.Context, req ai.Request) (ai.Response, error) {
	for _, b := range req.Messages[len(req.Messages)-1].Blocks {
		if b.Type == ai.BlockToolResult {
			text := "## Summary\nThe inventory-service crashed with 4,711 errors.\n\n## Observations\n- [Confirmed] <img src=x onerror=alert(1)> cache cold\n\n## Confidence\nHigh - sure."
			return ai.Response{StopReason: ai.StopEndTurn, Blocks: []ai.Block{ai.TextBlock(text)}}, nil
		}
	}
	return ai.Response{StopReason: ai.StopToolUse, Blocks: []ai.Block{
		{Type: ai.BlockToolUse, ID: "tu1", Name: "search_logs", Input: json.RawMessage(`{"level":"ERROR","limit":5}`)},
	}}, nil
}

func TestUnverifiedClaimsShown(t *testing.T) {
	e := newInvEnv(t, claimFake{})
	alice := e.withLogs(t, "alice@example.com", exploreLog)
	path := startInvestigation(t, e, alice, "What broke?")
	body := waitFinished(t, e, alice, path)
	for _, want := range []string{"Unverified claims", "unverified claim", `<q class="claim-text">inventory-service</q>`,
		`<q class="claim-text">4,711 errors</q>`, "&lt;img src=x onerror=alert(1)&gt;", "High confidence is stated, but only 0 verified",
		`<span class="level level-confirmed">Confirmed</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, "<img src=x") {
		t.Fatal("hostile markup rendered")
	}
}
