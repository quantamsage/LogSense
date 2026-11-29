package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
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
