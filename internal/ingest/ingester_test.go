package ingest_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"logsense/internal/database"
	"logsense/internal/ingest"
	"logsense/internal/logstore"
)

type env struct {
	db    *sql.DB
	store *logstore.Store
	user  int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "ingest.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	res, err := db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES ('a@b.co', 'h', 'now')`)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := res.LastInsertId()
	return &env{db: db, store: logstore.New(db), user: uid}
}

func (e *env) ingest(t *testing.T, name, content string, opts ingest.Options) ingest.Result {
	t.Helper()
	res, err := ingest.NewIngester(e.store, opts).Ingest(context.Background(), e.user, name, strings.NewReader(content))
	if err != nil {
		t.Fatalf("Ingest(%s): %v", name, err)
	}
	return res
}

func (e *env) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// assertConsistent checks that the stored counters match the stored rows.
func (e *env) assertConsistent(t *testing.T, res ingest.Result) logstore.Upload {
	t.Helper()
	u, err := e.store.GetUpload(context.Background(), e.user, res.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	stored := e.count(t, `SELECT COUNT(*) FROM logs WHERE upload_id = ?`, res.UploadID)
	unstructured := e.count(t, `SELECT COUNT(*) FROM logs WHERE upload_id = ? AND structured = 0`, res.UploadID)
	if u.SuccessfulRecords != stored || u.UnstructuredRecords != unstructured ||
		u.TotalRecords != u.SuccessfulRecords+u.FailedRecords || u.Status != res.Status ||
		u.SuccessfulRecords != res.Successful || u.FailedRecords != res.Failed {
		t.Fatalf("inconsistent stats: upload %+v, stored=%d unstructured=%d, result %+v", u, stored, unstructured, res)
	}
	return u
}

func TestNDJSONWithMalformedLines(t *testing.T) {
	e := newEnv(t)
	content := strings.Join([]string{
		`{"time":"2026-11-20T09:00:00Z","level":"info","msg":"start","service":"api"}`,
		``,
		`{"time":"2026-11-20T09:00:01Z","level":"error","msg":"boom","service":"api"`,
		`[1,2]`,
		`{"time":"2026-11-20T09:00:02Z","level":"warning","msg":"slow","service":"db"}`,
	}, "\n")
	res := e.ingest(t, "app.jsonl", content, ingest.Options{})
	if res.Status != ingest.StatusCompletedWithErrors || res.Successful != 2 || res.Failed != 2 || res.Total != 4 {
		t.Fatalf("result: %+v", res)
	}
	u := e.assertConsistent(t, res)
	if u.Format != ingest.FormatJSON || u.SizeBytes != int64(len(content)) || u.CompletedAt.IsZero() {
		t.Fatalf("upload metadata: %+v", u)
	}

	errs, total, _ := e.store.ParseErrors(context.Background(), e.user, res.UploadID, 10, 0)
	if total != 2 || errs[0].LineNumber != 3 || errs[1].LineNumber != 4 ||
		!strings.Contains(errs[0].Reason, "invalid JSON") || !strings.Contains(errs[1].Reason, "JSON object") {
		t.Fatalf("parse errors: %+v", errs)
	}
	// Line numbers refer to the file, counting the blank line.
	if n := e.count(t, `SELECT line_number FROM logs WHERE upload_id = ? AND message = 'slow'`, res.UploadID); n != 5 {
		t.Fatalf("line number = %d, want 5", n)
	}
}

func TestJSONArrayStreaming(t *testing.T) {
	e := newEnv(t)
	content := `[
	  {"ts": 1795165200, "level": "info", "msg": "a"},
	  {"ts": 1795165201, "level": "error", "msg": "b", "service": "pay"},
	  "not an object",
	  {"ts": 1795165202, "level": 40, "msg": "c"}
	]`
	res := e.ingest(t, "logs.json", content, ingest.Options{})
	if res.Status != ingest.StatusCompletedWithErrors || res.Successful != 3 || res.Failed != 1 {
		t.Fatalf("result: %+v", res)
	}
	e.assertConsistent(t, res)
	if n := e.count(t, `SELECT line_number FROM logs WHERE upload_id = ? AND message = 'c'`, res.UploadID); n != 4 {
		t.Fatalf("array position = %d, want 4", n)
	}
}

func TestJSONArraySyntaxErrorKeepsEarlierRecords(t *testing.T) {
	e := newEnv(t)
	res := e.ingest(t, "logs.json", `[{"msg":"a"},{"msg":"b"},{"msg": oops},{"msg":"d"}]`, ingest.Options{})
	if res.Status != ingest.StatusCompletedWithErrors || res.Successful != 2 || res.Failed != 1 {
		t.Fatalf("result: %+v", res)
	}
	if !strings.Contains(res.Message, "element 3") {
		t.Fatalf("message: %q", res.Message)
	}
	e.assertConsistent(t, res)
}

func TestPlainTextMixedFormatsAndStackTraces(t *testing.T) {
	e := newEnv(t)
	content := strings.Join([]string{
		"2026-11-20 09:14:03.120 ERROR [payment-service/db] Charge failed: database timeout",
		"java.sql.SQLTimeoutException: timeout after 5000ms",
		"\tat com.example.db.Pool.acquire(Pool.java:88)",
		"\tat com.example.pay.Charge.run(Charge.java:41)",
		"Caused by: java.net.SocketTimeoutException: Read timed out",
		`10.0.0.7 - - [20/Nov/2026:09:14:04 +0000] "POST /api/payments HTTP/1.1" 500 312`,
		`time=2026-11-20T09:14:05Z level=warn msg="retrying" service=gateway`,
		"<11>Nov 20 09:14:06 db-1 postgres[812]: could not connect",
		"=== deployment finished ===",
		`{"level":"info","msg":"json line in a text file"}`,
	}, "\r\n") + "\r\n"
	res := e.ingest(t, "mixed.log", content, ingest.Options{})
	if res.Status != ingest.StatusCompleted || res.Failed != 0 {
		t.Fatalf("result: %+v", res)
	}
	// 2 unstructured: the exception line (not indented) and the banner.
	if res.Successful != 7 || res.Unstructured != 2 {
		t.Fatalf("successful=%d unstructured=%d", res.Successful, res.Unstructured)
	}
	e.assertConsistent(t, res)

	var raw, msg string
	e.db.QueryRow(`SELECT raw_content, message FROM logs WHERE upload_id = ? AND line_number = 2`, res.UploadID).Scan(&raw, &msg)
	if !strings.Contains(raw, "Pool.java:88") || !strings.Contains(raw, "Caused by:") || strings.Contains(raw, "\r") {
		t.Fatalf("stack trace not attached to its record: %q", raw)
	}
	var levels []string
	rows, _ := e.db.Query(`SELECT COALESCE(level, '-') FROM logs WHERE upload_id = ? ORDER BY line_number`, res.UploadID)
	for rows.Next() {
		var l string
		rows.Scan(&l)
		levels = append(levels, l)
	}
	rows.Close()
	want := []string{"ERROR", "-", "ERROR", "WARN", "ERROR", "-", "INFO"}
	if fmt.Sprint(levels) != fmt.Sprint(want) {
		t.Fatalf("levels = %v, want %v", levels, want)
	}
}

func TestOverlongLinesAreRecordedFailures(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("x", 3000)
	content := "2026-11-20 09:00:00 INFO ok\n" + long + "\n2026-11-20 09:00:01 INFO after\n"
	res := e.ingest(t, "big-lines.log", content, ingest.Options{MaxLineBytes: 1024})
	if res.Successful != 2 || res.Failed != 1 || res.Status != ingest.StatusCompletedWithErrors {
		t.Fatalf("result: %+v", res)
	}
	errs, _, _ := e.store.ParseErrors(context.Background(), e.user, res.UploadID, 10, 0)
	if len(errs) != 1 || errs[0].LineNumber != 2 || !strings.Contains(errs[0].Reason, "longer than 1 KiB") || len(errs[0].RawExcerpt) > 310 {
		t.Fatalf("parse error: %+v", errs)
	}
	e.assertConsistent(t, res)
}

func TestStoredErrorDetailIsCappedButCountsStayAccurate(t *testing.T) {
	e := newEnv(t)
	var b strings.Builder
	for i := 0; i < 50; i++ {
		b.WriteString("{broken\n")
	}
	b.WriteString(`{"msg":"fine"}` + "\n")
	res := e.ingest(t, "x.ndjson", b.String(), ingest.Options{MaxStoredErrors: 10, BatchSize: 7})
	if res.Failed != 50 || res.Successful != 1 {
		t.Fatalf("result: %+v", res)
	}
	_, stored, _ := e.store.ParseErrors(context.Background(), e.user, res.UploadID, 100, 0)
	if stored != 10 {
		t.Fatalf("stored error details = %d, want 10", stored)
	}
	e.assertConsistent(t, res)
}

func TestValidationRejectsBeforeCreatingUpload(t *testing.T) {
	e := newEnv(t)
	cases := map[string]struct{ name, content, want string }{
		"extension":  {"app.exe", "hello", "unsupported file type"},
		"no ext":     {"README", "hello", "unsupported file type"},
		"empty":      {"a.log", "", "empty"},
		"whitespace": {"a.log", " \n\n\t ", "empty"},
		"binary nul": {"a.log", "abc\x00def", "binary"},
		"png":        {"a.log", "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR", "binary"},
		"gzip":       {"a.log", "\x1f\x8b\x08\x00\x00\x00\x00\x00", "binary"},
		"utf16":      {"a.log", "\xff\xfeh\x00i\x00", "UTF-16"},
		"no name":    {"../", "hello", "no name"},
	}
	for label, tc := range cases {
		_, err := ingest.NewIngester(e.store, ingest.Options{}).Ingest(context.Background(), e.user, tc.name, strings.NewReader(tc.content))
		var verr *ingest.ValidationError
		if !errors.As(err, &verr) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want validation error containing %q", label, err, tc.want)
		}
	}
	if n := e.count(t, `SELECT COUNT(*) FROM log_uploads`); n != 0 {
		t.Fatalf("rejected files created %d upload rows", n)
	}
}

func TestSizeLimitDiscardsPartialRecords(t *testing.T) {
	e := newEnv(t)
	line := "2026-11-20 09:00:00 INFO filler line\n"
	content := strings.Repeat(line, 3000) // ~110 KB
	res := e.ingest(t, "big.log", content, ingest.Options{MaxBytes: 64 * 1024, BatchSize: 100})
	if res.Status != ingest.StatusFailed || !strings.Contains(res.Message, "limit") {
		t.Fatalf("result: %+v", res)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM logs WHERE upload_id = ?`, res.UploadID); n != 0 {
		t.Fatalf("%d partial records left behind", n)
	}
	e.assertConsistent(t, res)

	// A file exactly at the limit is accepted.
	exact := strings.Repeat("a", 99) + "\n"
	res = e.ingest(t, "exact.log", strings.Repeat(exact, 10), ingest.Options{MaxBytes: 1000})
	if res.Status != ingest.StatusCompleted || res.Successful != 10 {
		t.Fatalf("file at the limit: %+v", res)
	}
}

func TestNoRecordsFails(t *testing.T) {
	e := newEnv(t)
	res := e.ingest(t, "bad.json", "{not json\n{also not\n", ingest.Options{})
	if res.Status != ingest.StatusFailed || res.Failed != 2 || !strings.Contains(res.Message, "None of the records") {
		t.Fatalf("result: %+v", res)
	}
	e.assertConsistent(t, res)
}

func TestFilenameSanitizing(t *testing.T) {
	for in, want := range map[string]string{
		"../../etc/passwd.log":            "passwd.log",
		`C:\Users\me\app.log`:             "app.log",
		"/var/log/app.log":                "app.log",
		"evil\x00name\n.log":              "evilname.log",
		"  spaced.log ":                   "spaced.log",
		"..":                              "",
		strings.Repeat("é", 200) + ".log": strings.Repeat("é", 127), // trimmed to <= 255 bytes on a rune boundary
	} {
		if got := ingest.SanitizeFilename(in); got != want {
			t.Errorf("SanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
	e := newEnv(t)
	res := e.ingest(t, "../../secret/app.log", "2026-11-20 09:00:00 INFO hi\n", ingest.Options{})
	u, _ := e.store.GetUpload(context.Background(), e.user, res.UploadID)
	if u.Filename != "app.log" {
		t.Fatalf("stored filename %q", u.Filename)
	}
}

func TestBOMAndInvalidUTF8(t *testing.T) {
	e := newEnv(t)
	res := e.ingest(t, "bom.log", "\xEF\xBB\xBF2026-11-20 09:00:00 INFO first\nbad \xff byte\n", ingest.Options{})
	if res.Successful != 2 {
		t.Fatalf("result: %+v", res)
	}
	var msg string
	e.db.QueryRow(`SELECT message FROM logs WHERE upload_id = ? AND line_number = 1`, res.UploadID).Scan(&msg)
	if msg != "first" {
		t.Fatalf("BOM not stripped: %q", msg)
	}
	e.db.QueryRow(`SELECT raw_content FROM logs WHERE upload_id = ? AND line_number = 2`, res.UploadID).Scan(&msg)
	if !strings.Contains(msg, "\uFFFD") {
		t.Fatalf("invalid UTF-8 not repaired: %q", msg)
	}
}

func TestBatchesAreCommittedIncrementally(t *testing.T) {
	e := newEnv(t)
	pr, pw := io.Pipe()
	done := make(chan ingest.Result, 1)
	go func() {
		res, err := ingest.NewIngester(e.store, ingest.Options{BatchSize: 100}).Ingest(context.Background(), e.user, "stream.log", pr)
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()

	write := func(from, to int) {
		for i := from; i < to; i++ {
			fmt.Fprintf(pw, "2026-11-20 09:00:00 INFO line %d\n", i)
		}
	}
	write(0, 5000) // well past the 64 KiB read buffer
	// Rows are visible before the file has been fully sent.
	deadline := time.Now().Add(5 * time.Second)
	for e.count(t, `SELECT COUNT(*) FROM logs`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no rows committed while the upload was still streaming")
		}
		time.Sleep(10 * time.Millisecond)
	}
	write(5000, 6000)
	pw.Close()
	res := <-done
	if res.Successful != 6000 || res.Status != ingest.StatusCompleted {
		t.Fatalf("result: %+v", res)
	}
}

func TestFailedBatchRollsBackAtomically(t *testing.T) {
	e := newEnv(t)
	// Make the 3rd insert of the second batch fail via a trigger.
	if _, err := e.db.Exec(`CREATE TRIGGER fail_line_7 BEFORE INSERT ON logs WHEN NEW.line_number = 7
		BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("2026-11-20 09:00:00 INFO x\n", 10)
	res, err := ingest.NewIngester(e.store, ingest.Options{BatchSize: 5}).Ingest(context.Background(), e.user, "t.log", strings.NewReader(content))
	if err == nil || res.Status != ingest.StatusFailed {
		t.Fatalf("expected an internal failure, got %+v, %v", res, err)
	}
	// The first batch (lines 1-5) committed; none of the failed batch did.
	if n := e.count(t, `SELECT COUNT(*) FROM logs`); n != 5 {
		t.Fatalf("rows = %d, want 5", n)
	}
	u, _ := e.store.GetUpload(context.Background(), e.user, res.UploadID)
	if u.SuccessfulRecords != 5 || u.Status != ingest.StatusFailed {
		t.Fatalf("upload: %+v", u)
	}
}

func TestLargeInput(t *testing.T) {
	if testing.Short() {
		t.Skip("large input")
	}
	e := newEnv(t)
	const lines = 100_000
	pr, pw := io.Pipe()
	go func() {
		levels := []string{"INFO", "WARN", "ERROR", "DEBUG"}
		for i := 0; i < lines; i++ {
			if i%1000 == 999 {
				fmt.Fprintf(pw, "{broken json %d\n", i) // unstructured in a text file
				continue
			}
			fmt.Fprintf(pw, "2026-11-20T09:%02d:%02dZ %s [svc-%d] request %d handled\n", (i/60)%60, i%60, levels[i%4], i%5, i)
		}
		pw.Close()
	}()
	start := time.Now()
	res, err := ingest.NewIngester(e.store, ingest.Options{}).Ingest(context.Background(), e.user, "large.log", pr)
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != lines || res.Successful != lines || res.Unstructured != lines/1000 || res.Status != ingest.StatusCompleted {
		t.Fatalf("result: %+v", res)
	}
	e.assertConsistent(t, res)
	if n := e.count(t, `SELECT COUNT(*) FROM logs WHERE level = 'ERROR'`); n != lines/4 { // replaced lines are never ERROR lines (i%4 == 3)
		t.Fatalf("ERROR rows = %d", n)
	}
	t.Logf("ingested %d lines in %v", lines, time.Since(start))
}

func TestUploadsAreIsolatedPerUser(t *testing.T) {
	e := newEnv(t)
	res := e.ingest(t, "a.jsonl", "{\"msg\":\"mine\"}\n{bad\n", ingest.Options{})
	other, _ := e.db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES ('b@b.co', 'h', 'now')`)
	otherID, _ := other.LastInsertId()
	ctx := context.Background()

	if _, err := e.store.GetUpload(ctx, otherID, res.UploadID); !errors.Is(err, logstore.ErrNotFound) {
		t.Fatalf("other user can read upload: %v", err)
	}
	if errs, total, _ := e.store.ParseErrors(ctx, otherID, res.UploadID, 10, 0); total != 0 || len(errs) != 0 {
		t.Fatal("other user can read parse errors")
	}
	if rows, _ := e.store.PreviewLogs(ctx, otherID, res.UploadID, 10); len(rows) != 0 {
		t.Fatal("other user can read log rows")
	}
	if list, _ := e.store.ListUploads(ctx, otherID, 10); len(list) != 0 {
		t.Fatal("other user sees uploads in history")
	}
	if c, _ := e.store.UserCounts(ctx, otherID); c.Uploads != 0 || c.Records != 0 {
		t.Fatalf("other user's counts: %+v", c)
	}
	if c, _ := e.store.UserCounts(ctx, e.user); c.Uploads != 1 || c.Records != 1 || c.FailedRecords != 1 {
		t.Fatalf("owner's counts: %+v", c)
	}
}

func TestMarkInterrupted(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.store.CreateUpload(ctx, e.user, "a.log", ingest.FormatText, time.Now())
	e.store.WriteBatch(ctx, id, e.user, ingest.Batch{Entries: []ingest.Entry{{LineNumber: 1, Message: "m", Raw: "m", Structured: true}}}, time.Now())

	n, err := e.store.MarkInterrupted(ctx, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("MarkInterrupted = %d, %v", n, err)
	}
	u, _ := e.store.GetUpload(ctx, e.user, id)
	if u.Status != ingest.StatusFailed || u.SuccessfulRecords != 0 || !strings.Contains(u.ErrorMessage, "interrupted") {
		t.Fatalf("upload after restart: %+v", u)
	}
	if c := e.count(t, `SELECT COUNT(*) FROM logs`); c != 0 {
		t.Fatalf("partial rows kept: %d", c)
	}
}
