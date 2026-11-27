package main

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"logsense/internal/database"
	"logsense/internal/ingest"
	"logsense/internal/logstore"
)

// The sample files are committed and deterministic, so their parse results
// are fixed. This guards both the samples and the parsers against drift.
func TestSampleFilesParseAsExpected(t *testing.T) {
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, _ := db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES ('d@example.com', 'h', 'now')`)
	uid, _ := res.LastInsertId()

	var out bytes.Buffer
	ing := ingest.NewIngester(logstore.New(db), ingest.Options{})
	if err := loadDir(context.Background(), ing, uid, "../../samples", &out); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + out.String())

	type stats struct{ total, ok, failed, unstructured int }
	want := map[string]stats{
		// 227 lines, of which 2 stack-trace lines attach to the line above;
		// the startup banner and the exception line are unstructured.
		"api-gateway.log": {225, 225, 0, 2},
		// One syslog line per record.
		"database-host.log": {12, 12, 0, 0},
		// One deliberately truncated JSON line.
		"services.jsonl": {238, 237, 1, 0},
	}
	rows, err := db.Query(`SELECT filename, total_records, successful_records, failed_records, unstructured_records FROM log_uploads`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var name string
		var s stats
		rows.Scan(&name, &s.total, &s.ok, &s.failed, &s.unstructured)
		if s != want[name] {
			t.Errorf("%s: got %+v, want %+v", name, s, want[name])
		}
		seen++
	}
	if seen != len(want) {
		t.Fatalf("loaded %d files, want %d", seen, len(want))
	}

	// Every stored record from the structured formats has a timestamp, level and service.
	assertNone(t, db, `SELECT COUNT(*) FROM logs WHERE structured = 1 AND (timestamp IS NULL OR level IS NULL OR service IS NULL)`)
	// The incident scenarios are present.
	for q, min := range map[string]int{
		`SELECT COUNT(*) FROM logs WHERE level = 'ERROR' AND service = 'payment-service' AND message LIKE '%database timeout%'`: 14,
		`SELECT COUNT(*) FROM logs WHERE service = 'api-gateway' AND message LIKE '%POST /api/payments 500%'`:                   14,
		`SELECT COUNT(*) FROM logs WHERE service = 'auth-service' AND message LIKE 'login failed%'`:                             12,
		`SELECT COUNT(*) FROM logs WHERE level = 'FATAL'`:                                                                       1, // the notification worker crash; the syslog "FATAL:" text has PRI severity err
	} {
		var n int
		db.QueryRow(q).Scan(&n)
		if n < min {
			t.Errorf("%s = %d, want at least %d", q, n, min)
		}
	}
	if !strings.Contains(out.String(), "completed with errors") {
		t.Errorf("summary output: %s", out.String())
	}
}

func assertNone(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%s = %d, want 0", q, n)
	}
}

func TestLoadDirRejectsEmptyDirectory(t *testing.T) {
	if err := loadDir(context.Background(), nil, 1, t.TempDir(), &bytes.Buffer{}); err == nil {
		t.Fatal("expected an error for a directory without log files")
	}
}
