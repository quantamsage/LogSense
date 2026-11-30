package web

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"logsense/internal/incident"
	"logsense/internal/investigation"
	"logsense/internal/logstore"
	"logsense/internal/tools"
)

// TestEndToEnd walks the whole product over HTTP with a scripted model:
// register, upload the sample files, explore, open the dashboard,
// investigate, ask a follow-up, generate and download a report, then delete
// an upload and see the report's evidence become unknown.
func TestEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end test")
	}
	p := &reportFake{}
	e := newEnvOpts(t, envOptions{
		maxUpload: 1 << 20,
		investigations: func(db *sql.DB, logs *logstore.Store) *investigation.Service {
			engine := investigation.NewEngine(p, tools.New(logs, nil), investigation.EngineConfig{MaxToolCalls: 5})
			svc := investigation.NewService(investigation.ServiceOptions{Engine: engine, Store: investigation.NewSQLStore(db), Timeout: time.Minute})
			t.Cleanup(func() { svc.Shutdown(context.Background()) })
			return svc
		},
		reports: func(db *sql.DB, logs *logstore.Store, inv *investigation.Service) *incident.Generator {
			return incident.NewGenerator(incident.GeneratorOptions{Provider: p, Investigations: inv, Logs: logs, Store: incident.NewStore(db), Timeout: time.Minute})
		},
	})

	// 1. Register.
	c := e.client(t)
	if resp := e.register(t, c, "e2e@example.com"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("register: %d", resp.StatusCode)
	}

	// 2. Upload the three sample files through the upload form.
	var uploads []string
	for _, name := range []string{"api-gateway.log", "database-host.log", "services.jsonl"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "samples", name))
		if err != nil {
			t.Fatal(err)
		}
		token := csrfToken(t, c, e.srv.URL+"/uploads/new")
		resp, _ := e.upload(t, c, string(data), uploadOpts{token: token, filename: name})
		id := uploadID(t, resp)
		uploads = append(uploads, "/uploads/"+strconv.FormatInt(id, 10))
		_, body := get(t, c, e.srv.URL+uploads[len(uploads)-1])
		if !strings.Contains(body, name) || !strings.Contains(body, "status-completed") {
			t.Fatalf("upload %s not completed", name)
		}
	}
	_, body := get(t, c, e.srv.URL+"/uploads")
	if !strings.Contains(body, "3 uploads") || !strings.Contains(body, "474 stored entries") {
		t.Fatalf("upload history totals: %.600s", body)
	}

	// 3. Explore: a search and a level filter run on the server.
	resp, body := get(t, c, e.srv.URL+"/logs?q=timeout&level=ERROR")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "timeout") || !strings.Contains(body, "sev-ERROR") {
		t.Fatalf("explorer: %d", resp.StatusCode)
	}
	logID := regexp.MustCompile(`href="/logs/(\d+)"`).FindStringSubmatch(body)
	if logID == nil {
		t.Fatal("no log entry links")
	}
	if resp, body := get(t, c, e.srv.URL+"/logs/"+logID[1]); resp.StatusCode != http.StatusOK || !strings.Contains(body, "timeout") {
		t.Fatalf("log detail: %d", resp.StatusCode)
	}

	// 4. Dashboard figures come from the stored rows.
	resp, body = get(t, c, e.srv.URL+"/")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "474") || !strings.Contains(body, "payment-service") {
		t.Fatalf("dashboard: %d", resp.StatusCode)
	}

	// 5. Investigate, then ask a follow-up.
	invPath := startInvestigation(t, e, c, "Why is my application returning so many HTTP 500 errors?")
	body = waitFinished(t, e, c, invPath)
	if !strings.Contains(body, "status-completed") || !strings.Contains(body, "#1 search_logs") {
		t.Fatalf("investigation: %.800s", body)
	}
	token := csrfToken(t, c, e.srv.URL+invPath)
	resp, _ = post(t, c, e.srv.URL+invPath+"/follow-ups", url.Values{"csrf_token": {token}, "question": {"What happened just before the first error?"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("follow-up: %d", resp.StatusCode)
	}
	body = waitFinished(t, e, c, invPath)
	if !strings.Contains(body, `id="turn-2"`) || !strings.Contains(body, "Generate incident report") {
		t.Fatal("follow-up turn or report button missing")
	}

	// 6. Generate a report and download it.
	resp, _ = generateReport(t, e, c, invPath)
	repPath := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || !reportLoc.MatchString(repPath) {
		t.Fatalf("report: %d", resp.StatusCode)
	}
	_, body = get(t, c, e.srv.URL+repPath)
	if !strings.Contains(body, "Likely root cause") || !regexp.MustCompile(`<a class="cite" href="/logs/\d+">`).MatchString(body) {
		t.Fatal("report page has no evidence link")
	}
	resp, md := get(t, c, e.srv.URL+repPath+"/report.md")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") ||
		!strings.Contains(md, "## Recommended remediation") {
		t.Fatalf("markdown download: %d", resp.StatusCode)
	}
	if _, list := get(t, c, e.srv.URL+"/reports"); !strings.Contains(list, repPath) {
		t.Fatal("report not listed")
	}

	// 7. Delete every upload: the investigation and report remain, and
	// their evidence shows as unknown.
	for _, u := range uploads {
		token := csrfToken(t, c, e.srv.URL+u)
		if resp, _ := post(t, c, e.srv.URL+u+"/delete", url.Values{"csrf_token": {token}, "confirm": {"yes"}}); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("delete %s: %d", u, resp.StatusCode)
		}
	}
	if _, body := get(t, c, e.srv.URL+"/logs"); regexp.MustCompile(`href="/logs/\d+"`).MatchString(body) {
		t.Fatal("entries remain after deleting every upload")
	}
	resp, body = get(t, c, e.srv.URL+repPath)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "(unknown)") || regexp.MustCompile(`href="/logs/\d+"`).MatchString(body) {
		t.Fatalf("report after deletion: %d", resp.StatusCode)
	}
	if resp, _ := get(t, c, e.srv.URL+invPath); resp.StatusCode != http.StatusOK {
		t.Fatalf("investigation after deletion: %d", resp.StatusCode)
	}
}
