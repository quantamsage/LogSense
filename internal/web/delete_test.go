package web

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestDeleteUploadKeepsInvestigationsAndShowsCitationsAsUnknown(t *testing.T) {
	e := newReportEnv(t, &reportFake{})
	alice := e.withLogFile(t, "alice@example.com", "app.jsonl", exploreLog)
	var uploadID int64
	if err := e.db.QueryRow(`SELECT id FROM log_uploads`).Scan(&uploadID); err != nil {
		t.Fatal(err)
	}
	invPath := startInvestigation(t, e, alice, "Why are payments failing?")
	waitFinished(t, e, alice, invPath)
	resp, _ := generateReport(t, e, alice, invPath)
	repPath := resp.Header.Get("Location")
	if !reportLoc.MatchString(repPath) {
		t.Fatalf("generate: %d", resp.StatusCode)
	}
	uploadPath := "/uploads/" + strconv.FormatInt(uploadID, 10)
	deletePath := uploadPath + "/delete"

	// The detail page offers deletion with a confirmation box.
	_, body := get(t, alice, e.srv.URL+uploadPath)
	if !strings.Contains(body, `action="`+deletePath+`"`) || !strings.Contains(body, `name="confirm"`) {
		t.Fatal("no delete form")
	}
	token := csrfToken(t, alice, e.srv.URL+uploadPath)

	// CSRF, confirmation and ownership are required.
	if resp, _ := post(t, alice, e.srv.URL+deletePath, url.Values{"confirm": {"yes"}}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	if resp, body := post(t, alice, e.srv.URL+deletePath, url.Values{"csrf_token": {token}}); resp.StatusCode != http.StatusBadRequest ||
		!strings.Contains(body, "Tick the confirmation box") {
		t.Fatalf("no confirm: %d", resp.StatusCode)
	}
	bob, _ := e.loggedIn(t, "bob@example.com")
	bobToken := csrfToken(t, bob, e.srv.URL+"/uploads")
	for _, f := range []url.Values{{"csrf_token": {bobToken}, "confirm": {"yes"}}, {"csrf_token": {bobToken}}} {
		if resp, _ := post(t, bob, e.srv.URL+deletePath, f); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("bob delete: %d", resp.StatusCode)
		}
	}
	var n int
	e.db.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&n)
	if n == 0 {
		t.Fatal("logs deleted by a refused request")
	}

	resp, _ = post(t, alice, e.srv.URL+deletePath, url.Values{"csrf_token": {token}, "confirm": {"yes"}})
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/uploads?deleted=") {
		t.Fatalf("delete: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body = get(t, alice, e.srv.URL+resp.Header.Get("Location"))
	if !strings.Contains(body, "Upload deleted") || !strings.Contains(body, "No uploads yet") {
		t.Fatal("upload list after delete")
	}
	for _, q := range []string{"SELECT COUNT(*) FROM logs", "SELECT COUNT(*) FROM parse_errors", "SELECT COUNT(*) FROM logs_fts WHERE logs_fts MATCH '\"timeout\"'"} {
		if err := e.db.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s = %d (%v)", q, n, err)
		}
	}
	if resp, _ := get(t, alice, e.srv.URL+uploadPath); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted upload page: %d", resp.StatusCode)
	}

	// The investigation and the report remain; their citations are unknown
	// and no longer linked.
	resp, body = get(t, alice, e.srv.URL+invPath)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "(unknown)") || regexp.MustCompile(`href="/logs/\d+"`).MatchString(body) {
		t.Fatalf("investigation after delete: %d", resp.StatusCode)
	}
	resp, body = get(t, alice, e.srv.URL+repPath)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "no longer exists") || regexp.MustCompile(`href="/logs/\d+"`).MatchString(body) {
		t.Fatalf("report after delete: %d", resp.StatusCode)
	}
	// A new report cannot use the deleted evidence.
	resp, _ = generateReport(t, e, alice, invPath)
	_, body = get(t, alice, e.srv.URL+resp.Header.Get("Location"))
	if !strings.Contains(body, "no longer exist") {
		t.Fatal("regenerated report does not mention the deleted evidence")
	}
}
