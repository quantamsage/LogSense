package web

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type uploadOpts struct {
	token       string // "" = omit the csrf part
	tokenAfter  bool   // put the token after the file part
	headerToken string // X-CSRF-Token header
	filename    string
	origin      string
}

// uploadRequest builds a multipart upload body in the given part order.
func (e *testEnv) upload(t *testing.T, c *http.Client, content string, o uploadOpts) (*http.Response, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	writeToken := func() {
		if o.token != "" {
			mw.WriteField("csrf_token", o.token)
		}
	}
	if !o.tokenAfter {
		writeToken()
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="`+o.filename+`"`)
	h.Set("Content-Type", "application/octet-stream")
	fw, _ := mw.CreatePart(h)
	io.WriteString(fw, content)
	if o.tokenAfter {
		writeToken()
	}
	mw.Close()

	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/uploads", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if o.headerToken != "" {
		req.Header.Set(csrfHeader, o.headerToken)
	}
	if o.origin != "" {
		req.Header.Set("Origin", o.origin)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *testEnv) loggedIn(t *testing.T, email string) (*http.Client, string) {
	t.Helper()
	c := e.client(t)
	e.register(t, c, email)
	return c, csrfToken(t, c, e.srv.URL+"/uploads/new")
}

var uploadIDRe = regexp.MustCompile(`^/uploads/(\d+)$`)

func uploadID(t *testing.T, resp *http.Response) int64 {
	t.Helper()
	m := uploadIDRe.FindStringSubmatch(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusSeeOther || m == nil {
		t.Fatalf("upload not accepted: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)
	return id
}

const sampleLog = "2026-11-20 09:14:03 ERROR [payment-service] database timeout\n" +
	"2026-11-20 09:14:04 INFO [api-gateway] retrying <script>alert(1)</script>\n"

func TestUploadPlainTextAndViewDetail(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")
	resp, _ := e.upload(t, c, sampleLog, uploadOpts{token: token, filename: "app.log"})
	id := uploadID(t, resp)

	resp, body := get(t, c, e.srv.URL+"/uploads/"+strconv.FormatInt(id, 10))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail: %d", resp.StatusCode)
	}
	for _, want := range []string{"app.log", "payment-service", "database timeout", "completed", "sev-ERROR"} {
		if !strings.Contains(body, want) {
			t.Errorf("detail page missing %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("log content rendered unescaped")
	}

	_, history := get(t, c, e.srv.URL+"/uploads")
	if !strings.Contains(history, "app.log") {
		t.Fatal("upload missing from history")
	}
	_, dash := get(t, c, e.srv.URL+"/")
	if !strings.Contains(dash, `<div class="stat-value">2</div>`) || strings.Contains(dash, "No log data yet") {
		t.Fatal("dashboard does not show the stored record count")
	}
}

func TestUploadJSONWithParseErrors(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")
	content := `{"level":"info","msg":"ok"}` + "\n" + `{"level":"error","msg":"<b>broken` + "\n"
	resp, _ := e.upload(t, c, content, uploadOpts{token: token, filename: "events.jsonl"})
	id := uploadID(t, resp)

	_, body := get(t, c, e.srv.URL+"/uploads/"+strconv.FormatInt(id, 10))
	for _, want := range []string{"completed with errors", "invalid JSON", "&lt;b&gt;broken"} {
		if !strings.Contains(body, want) {
			t.Errorf("detail page missing %q", want)
		}
	}
	u, _ := e.logs.GetUpload(context.Background(), 1, id)
	if u.TotalRecords != 2 || u.SuccessfulRecords != 1 || u.FailedRecords != 1 {
		t.Fatalf("stats: %+v", u)
	}
}

func TestUploadValidationErrorsShowOnForm(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")
	for _, tc := range []struct{ name, content, want string }{
		{"virus.exe", "MZ", "unsupported file type"},
		{"empty.log", "", "empty"},
		{"image.log", "\x89PNG\r\n\x1a\n\x00\x00", "binary"},
		{"", sampleLog, "Choose a file"},
	} {
		resp, body := e.upload(t, c, tc.content, uploadOpts{token: token, filename: tc.name})
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, tc.want) {
			t.Errorf("%q: status %d, body missing %q", tc.name, resp.StatusCode, tc.want)
		}
	}
	if list, _ := e.logs.ListUploads(context.Background(), 1, 10); len(list) != 0 {
		t.Fatalf("rejected files created uploads: %d", len(list))
	}
}

func TestUploadSizeLimit(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")

	// Larger than the limit plus multipart allowance: rejected up front.
	huge := strings.Repeat("2026-11-20 09:00:00 INFO padding\n", (testMaxUpload+multipartOverhead)/30+10)
	resp, body := e.upload(t, c, huge, uploadOpts{token: token, filename: "huge.log"})
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(body, "limit") {
		t.Fatalf("huge upload: %d", resp.StatusCode)
	}

	// Over the file limit but within the request allowance: processed, then failed and discarded.
	over := strings.Repeat("2026-11-20 09:00:00 INFO padding\n", testMaxUpload/30+100)
	resp, _ = e.upload(t, c, over, uploadOpts{token: token, filename: "over.log"})
	id := uploadID(t, resp)
	u, _ := e.logs.GetUpload(context.Background(), 1, id)
	if u.Status != "failed" || u.SuccessfulRecords != 0 || !strings.Contains(u.ErrorMessage, "limit") {
		t.Fatalf("oversized file: %+v", u)
	}
}

func TestUploadCSRF(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")

	for label, o := range map[string]uploadOpts{
		"no token":          {filename: "a.log"},
		"wrong token":       {token: strings.Repeat("A", 43), filename: "a.log"},
		"token after file":  {token: token, tokenAfter: true, filename: "a.log"},
		"wrong header":      {headerToken: strings.Repeat("B", 43), filename: "a.log"},
		"cross-site origin": {token: token, filename: "a.log", origin: "https://evil.example"},
	} {
		resp, _ := e.upload(t, c, sampleLog, o)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", label, resp.StatusCode)
		}
	}
	if list, _ := e.logs.ListUploads(context.Background(), 1, 10); len(list) != 0 {
		t.Fatalf("forged uploads were stored: %d", len(list))
	}

	// A valid token from another browser does not match this browser's cookie.
	other := e.client(t)
	e.register(t, other, "mallory@example.com")
	foreign := csrfToken(t, other, e.srv.URL+"/uploads/new")
	if resp, _ := e.upload(t, c, sampleLog, uploadOpts{token: foreign, filename: "a.log"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign token accepted: %d", resp.StatusCode)
	}

	// The header form is accepted too (for scripted clients).
	resp, _ := e.upload(t, c, sampleLog, uploadOpts{headerToken: token, filename: "a.log"})
	uploadID(t, resp)
}

func TestUploadPathTraversalFilename(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")
	resp, _ := e.upload(t, c, sampleLog, uploadOpts{token: token, filename: `..\..\windows\evil.log`})
	id := uploadID(t, resp)
	u, _ := e.logs.GetUpload(context.Background(), 1, id)
	if u.Filename != "evil.log" {
		t.Fatalf("stored filename %q", u.Filename)
	}
}

func TestUploadsAreOwnerOnly(t *testing.T) {
	e := newEnv(t)
	alice, token := e.loggedIn(t, "alice@example.com")
	resp, _ := e.upload(t, alice, "{bad\n", uploadOpts{token: token, filename: "secret.jsonl"})
	id := strconv.FormatInt(uploadID(t, resp), 10)

	bob, _ := e.loggedIn(t, "bob@example.com")
	if r, _ := get(t, bob, e.srv.URL+"/uploads/"+id); r.StatusCode != http.StatusNotFound {
		t.Fatalf("other user's upload: %d", r.StatusCode)
	}
	if _, body := get(t, bob, e.srv.URL+"/uploads"); strings.Contains(body, "secret.jsonl") {
		t.Fatal("other user's upload listed in history")
	}
	if _, body := get(t, bob, e.srv.URL+"/"); !strings.Contains(body, "No log data yet") {
		t.Fatal("other user's data counted on dashboard")
	}
	for _, path := range []string{"/uploads/abc", "/uploads/0", "/uploads/999"} {
		if r, _ := get(t, alice, e.srv.URL+path); r.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", path, r.StatusCode)
		}
	}
	// Anonymous users are sent to login.
	if r, _ := get(t, e.client(t), e.srv.URL+"/uploads/"+id); r.StatusCode != http.StatusSeeOther {
		t.Fatalf("anonymous: %d", r.StatusCode)
	}
}

func TestParseErrorPagination(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")
	var b strings.Builder
	for i := 0; i < 120; i++ {
		b.WriteString("{bad " + strconv.Itoa(i) + "\n")
	}
	b.WriteString(`{"msg":"ok"}` + "\n")
	resp, _ := e.upload(t, c, b.String(), uploadOpts{token: token, filename: "bad.jsonl"})
	id := strconv.FormatInt(uploadID(t, resp), 10)

	_, page1 := get(t, c, e.srv.URL+"/uploads/"+id)
	if !strings.Contains(page1, "Page 1 of 3") || !strings.Contains(page1, "{bad 0") || strings.Contains(page1, "{bad 60") {
		t.Fatal("first page of parse errors wrong")
	}
	_, page3 := get(t, c, e.srv.URL+"/uploads/"+id+"?page=3")
	if !strings.Contains(page3, "{bad 119") || strings.Contains(page3, "{bad 0\n") {
		t.Fatal("last page of parse errors wrong")
	}
}

func TestOtherPostsStillRequireCSRFForMultipart(t *testing.T) {
	// The deferred multipart check is only for POST /uploads; every other
	// route refuses multipart bodies outright, with or without a token.
	e := newEnv(t)
	c := e.client(t)
	e.register(t, c, "alice@example.com")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("x", "y")
	mw.Close()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/logout", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("multipart logout without token: %d", resp.StatusCode)
	}
	token := csrfToken(t, c, e.srv.URL+"/uploads/new")
	req, _ = http.NewRequest(http.MethodPost, e.srv.URL+"/investigations", strings.NewReader(body.String()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(csrfHeader, token)
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("multipart investigation with header token: %d", resp.StatusCode)
	}
}

func TestFormBodiesAreCapped(t *testing.T) {
	e := newEnv(t)
	c, token := e.loggedIn(t, "alice@example.com")
	// A JSON body with a header token skips form parsing in the middleware
	// but is still capped for the handler.
	big := strings.Repeat("x", maxFormBytes+10)
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/investigations", strings.NewReader("question="+big))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(csrfHeader, token)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusSeeOther || resp.StatusCode == http.StatusOK {
		t.Fatalf("oversized form accepted: %d", resp.StatusCode)
	}
	resp, _ = post(t, c, e.srv.URL+"/investigations", url.Values{"csrf_token": {token}, "question": {big}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized urlencoded form: %d", resp.StatusCode)
	}
}
