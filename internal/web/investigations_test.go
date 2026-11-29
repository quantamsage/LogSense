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
	"sync"
	"testing"
	"time"

	"logsense/internal/ai"
	"logsense/internal/investigation"
	"logsense/internal/logstore"
	"logsense/internal/tools"
)

// webFake is a scripted provider: it searches the user's errors, then
// answers citing the first returned entry, an invented ID and some markup.
// gate, when set, blocks the first call until closed.
type webFake struct {
	gate chan struct{}
	once sync.Once
}

func (f *webFake) Name() string  { return "fake" }
func (f *webFake) Model() string { return "web-1" }

var idInResult = regexp.MustCompile(`"id":(\d+)`)

func (f *webFake) Send(ctx context.Context, req ai.Request) (ai.Response, error) {
	if f.gate != nil {
		f.once.Do(func() {
			select {
			case <-f.gate:
			case <-ctx.Done():
			}
		})
	}
	last := req.Messages[len(req.Messages)-1]
	for _, b := range last.Blocks {
		if b.Type == ai.BlockToolResult {
			id := "0"
			if m := idInResult.FindStringSubmatch(b.Content); m != nil {
				id = m[1]
			}
			text := fmt.Sprintf("## Summary\nThe database timed out [log:%s]. <script>alert('xss')</script>\n\n## Evidence\n- [log:%s]\n- [log:987654]\n\n## Confidence\nLow - test.", id, id)
			return ai.Response{StopReason: ai.StopEndTurn, Blocks: []ai.Block{ai.TextBlock(text)}}, nil
		}
	}
	return ai.Response{StopReason: ai.StopToolUse, Blocks: []ai.Block{
		{Type: ai.BlockToolUse, ID: "tu1", Name: "search_logs", Input: json.RawMessage(`{"level":"ERROR","limit":5}`)},
	}}, nil
}

func newInvEnv(t *testing.T, p ai.Provider) *testEnv {
	return newEnvWith(t, func(db *sql.DB, logs *logstore.Store) *investigation.Service {
		var engine *investigation.Engine
		if p != nil {
			engine = investigation.NewEngine(p, tools.New(logs, nil), investigation.EngineConfig{MaxToolCalls: 5})
		}
		svc := investigation.NewService(investigation.ServiceOptions{Engine: engine, Store: investigation.NewSQLStore(db), Timeout: time.Minute})
		t.Cleanup(func() { svc.Shutdown(context.Background()) })
		return svc
	})
}

var investigationLoc = regexp.MustCompile(`^/investigations/(\d+)$`)

func startInvestigation(t *testing.T, e *testEnv, c *http.Client, question string) string {
	t.Helper()
	token := csrfToken(t, c, e.srv.URL+"/investigate")
	resp, body := post(t, c, e.srv.URL+"/investigations", url.Values{"question": {question}, "csrf_token": {token}})
	if resp.StatusCode != http.StatusSeeOther || !investigationLoc.MatchString(resp.Header.Get("Location")) {
		t.Fatalf("start: %d %s %.300s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	return resp.Header.Get("Location")
}

func waitFinished(t *testing.T, e *testEnv, c *http.Client, path string) string {
	t.Helper()
	for i := 0; i < 500; i++ {
		resp, body := get(t, c, e.srv.URL+path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("detail: %d", resp.StatusCode)
		}
		if !strings.Contains(body, `http-equiv="refresh"`) {
			return body
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("investigation never finished")
	return ""
}

func TestInvestigationNotConfigured(t *testing.T) {
	for name, env := range map[string]func(*testing.T) *testEnv{
		"no service": newEnv,
		"no engine":  func(t *testing.T) *testEnv { return newInvEnv(t, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			c, _ := e.loggedIn(t, "alice@example.com")
			resp, body := get(t, c, e.srv.URL+"/investigate")
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, "AI is not configured") || !strings.Contains(body, `disabled`) {
				t.Fatalf("page: %d", resp.StatusCode)
			}
			if !strings.Contains(body, `href="/investigate"`) || !strings.Contains(body, `href="/investigations"`) {
				t.Fatal("sidebar links missing")
			}
			token := csrfToken(t, c, e.srv.URL+"/investigate")
			resp, body = post(t, c, e.srv.URL+"/investigations", url.Values{"question": {"Why errors?"}, "csrf_token": {token}})
			if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "not configured") {
				t.Fatalf("post: %d", resp.StatusCode)
			}
			if resp, body := get(t, c, e.srv.URL+"/investigations"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "No investigations yet") {
				t.Fatalf("history: %d", resp.StatusCode)
			}
			if resp, _ := get(t, c, e.srv.URL+"/investigations/1"); resp.StatusCode != http.StatusNotFound {
				t.Fatalf("detail: %d", resp.StatusCode)
			}
		})
	}
}

func TestInvestigationFlowAndIsolation(t *testing.T) {
	gate := make(chan struct{})
	e := newInvEnv(t, &webFake{gate: gate})
	alice := e.withLogs(t, "alice@example.com", exploreLog)

	path := startInvestigation(t, e, alice, `Why <b>errors</b>?`)

	// While running: meta refresh, escaped question, no tool calls yet.
	resp, body := get(t, alice, e.srv.URL+path)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `<meta http-equiv="refresh" content="3">`) ||
		!strings.Contains(body, "Why &lt;b&gt;errors&lt;/b&gt;?") || !strings.Contains(body, "status-running") {
		t.Fatalf("running page: %d %.500s", resp.StatusCode, body)
	}
	// A second investigation for the same user is refused while one runs.
	token := csrfToken(t, alice, e.srv.URL+"/investigate")
	if resp, _ := post(t, alice, e.srv.URL+"/investigations", url.Values{"question": {"Another one?"}, "csrf_token": {token}}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("concurrent: %d", resp.StatusCode)
	}
	close(gate)
	body = waitFinished(t, e, alice, path)

	for _, want := range []string{"status-completed", "Analysis", "#1 search_logs", "&#34;level&#34;: &#34;ERROR&#34;",
		"log 987654 (unverified)", "does not exist in your logs", "confidence: low", "&lt;script&gt;alert("} {
		if !strings.Contains(body, want) {
			t.Errorf("detail missing %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(") || strings.Contains(body, `href="/logs/987654"`) {
		t.Fatal("unsafe output: raw script or link to an invented entry")
	}
	m := regexp.MustCompile(`<a class="cite" href="/logs/(\d+)">`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no verified citation link")
	}
	if resp, _ := get(t, alice, e.srv.URL+"/logs/"+m[1]); resp.StatusCode != http.StatusOK {
		t.Fatalf("cited entry not viewable: %d", resp.StatusCode)
	}

	// History lists it.
	if _, hist := get(t, alice, e.srv.URL+"/investigations"); !strings.Contains(hist, path) {
		t.Fatal("history missing the investigation")
	}

	// Another user gets 404 and an empty history.
	bob, _ := e.loggedIn(t, "bob@example.com")
	if resp, _ := get(t, bob, e.srv.URL+path); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bob detail: %d", resp.StatusCode)
	}
	if _, hist := get(t, bob, e.srv.URL+"/investigations"); strings.Contains(hist, path) || !strings.Contains(hist, "No investigations yet") {
		t.Fatal("bob sees alice's history")
	}
	for _, bad := range []string{"/investigations/abc", "/investigations/0", "/investigations/-1", "/investigations/99999"} {
		if resp, _ := get(t, alice, e.srv.URL+bad); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", bad, resp.StatusCode)
		}
	}
}

func TestInvestigationCSRFAndValidation(t *testing.T) {
	e := newInvEnv(t, &webFake{})
	c, _ := e.loggedIn(t, "alice@example.com")

	// No token, wrong token, cross-origin: rejected before anything starts.
	if resp, _ := post(t, c, e.srv.URL+"/investigations", url.Values{"question": {"Why errors?"}}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	if resp, _ := post(t, c, e.srv.URL+"/investigations", url.Values{"question": {"Why errors?"}, "csrf_token": {strings.Repeat("A", 43)}}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}
	token := csrfToken(t, c, e.srv.URL+"/investigate")
	if resp, _ := post(t, c, e.srv.URL+"/investigations", url.Values{"question": {"Why errors?"}, "csrf_token": {token}}, "Origin", "https://evil.example"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross origin: %d", resp.StatusCode)
	}
	if _, hist := get(t, c, e.srv.URL+"/investigations"); !strings.Contains(hist, "No investigations yet") {
		t.Fatal("a rejected request started an investigation")
	}

	// Invalid questions are re-shown with the error.
	resp, body := post(t, c, e.srv.URL+"/investigations", url.Values{"question": {"why"}, "csrf_token": {token}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "at least 5 characters") {
		t.Fatalf("short question: %d", resp.StatusCode)
	}
	resp, body = post(t, c, e.srv.URL+"/investigations", url.Values{"question": {strings.Repeat("é", 2001)}, "csrf_token": {token}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "2000 characters") {
		t.Fatalf("long question: %d", resp.StatusCode)
	}

	// Anonymous users are sent to log in.
	anon := e.client(t)
	if resp, _ := get(t, anon, e.srv.URL+"/investigations/1"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
}

func TestLinkCitations(t *testing.T) {
	statuses := map[int64]investigation.CitationStatus{1: investigation.CitationVerified, 2: investigation.CitationNotRetrieved}
	segs := linkCitations("a [log:1] b [log:2] c [log:3]", statuses)
	got := ""
	for _, s := range segs {
		if s.LogID != 0 {
			got += fmt.Sprintf("<%d:%s>", s.LogID, s.Status)
		} else {
			got += s.Text
		}
	}
	if got != "a <1:verified> b <2:not_retrieved> c <3:unknown>" {
		t.Fatalf("got %q", got)
	}
	segs = linkCitations("- [Confirmed] pool full [log:1]; [possible] cause [log:x]", statuses)
	got = ""
	for _, s := range segs {
		switch {
		case s.Level != "":
			got += "{" + s.Level + "|" + s.LevelName + "}"
		case s.LogID != 0:
			got += fmt.Sprintf("<%d>", s.LogID)
		default:
			got += s.Text
		}
	}
	if got != "- {confirmed|Confirmed} pool full <1>; {possible|Possible} cause [log:x]" {
		t.Fatalf("levels: %q", got)
	}
}
