package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestHistoryPagination(t *testing.T) {
	e := newReportEnv(t, nil)
	c, _ := e.loggedIn(t, "alice@example.com")
	u, err := e.auth.Authenticate(context.Background(), "alice@example.com", password)
	if err != nil {
		t.Fatal(err)
	}
	// 30 uploads, investigations and reports, inserted directly.
	for i := 1; i <= 30; i++ {
		ts := fmt.Sprintf("2026-11-20T09:%02d:00.000000Z", i)
		mustExec := func(q string, args ...any) {
			t.Helper()
			if _, err := e.db.Exec(q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		mustExec(`INSERT INTO log_uploads (user_id, filename, format, status, uploaded_at, completed_at) VALUES (?, ?, 'text', 'completed', ?, ?)`,
			u.ID, fmt.Sprintf("file-%02d.log", i), ts, ts)
		mustExec(`INSERT INTO investigations (id, user_id, question, status, model, created_at, completed_at) VALUES (?, ?, ?, 'completed', 'fake/m', ?, ?)`,
			i, u.ID, fmt.Sprintf("Question number %02d about errors", i), ts, ts)
		mustExec(`INSERT INTO incident_reports (user_id, investigation_id, title, report_content, model, created_at) VALUES (?, ?, ?, '{}', 'fake/m', ?)`,
			u.ID, i, fmt.Sprintf("Report title %02d", i), ts)
	}
	for _, tc := range []struct{ path, first, last, notOnPage1 string }{
		{"/uploads", "file-30.log", "file-06.log", "file-05.log"},
		{"/investigations", "Question number 30", "Question number 06", "Question number 05"},
		{"/reports", "Report title 30", "Report title 06", "Report title 05"},
	} {
		resp, body := get(t, c, e.srv.URL+tc.path)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, tc.first) || !strings.Contains(body, tc.last) ||
			strings.Contains(body, tc.notOnPage1) || !strings.Contains(body, `href="`+tc.path+`?page=2"`) || strings.Contains(body, `rel="prev"`) {
			t.Errorf("%s page 1: %d", tc.path, resp.StatusCode)
		}
		resp, body = get(t, c, e.srv.URL+tc.path+"?page=2")
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, tc.notOnPage1) || strings.Contains(body, tc.first) ||
			strings.Contains(body, `rel="next"`) || !strings.Contains(body, `href="`+tc.path+`"`) {
			t.Errorf("%s page 2: %d", tc.path, resp.StatusCode)
		}
		if resp, body := get(t, c, e.srv.URL+tc.path+"?page=9"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "past the end") {
			t.Errorf("%s past the end: %d", tc.path, resp.StatusCode)
		}
		for _, bad := range []string{"?page=-1", "?page=abc", "?page=99999999999999999999"} {
			if resp, body := get(t, c, e.srv.URL+tc.path+bad); resp.StatusCode != http.StatusOK || !strings.Contains(body, tc.first) {
				t.Errorf("%s%s: %d", tc.path, bad, resp.StatusCode)
			}
		}
	}
	// Filters are kept across pages.
	_, body := get(t, c, e.srv.URL+"/investigations?status=completed")
	if !strings.Contains(body, "page=2&amp;status=completed") {
		t.Fatal("pagination drops the filters")
	}
	_, body = get(t, c, e.srv.URL+"/uploads")
	if !strings.Contains(body, "30 uploads") {
		t.Fatal("upload totals missing")
	}
}
