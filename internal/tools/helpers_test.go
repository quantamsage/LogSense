package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"logsense/internal/database"
	"logsense/internal/ingest"
	"logsense/internal/logstore"
)

// sampleClock pins the year for syslog lines in the samples.
var sampleClock = time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)

type fixture struct {
	db    *sql.DB
	store *logstore.Store
	exec  *Executor
	userA int64
	userB int64
}

// newFixture loads samples/ for user A. User B gets one small upload of its
// own so every authorization test has data on both sides.
func newFixture(t testing.TB) *fixture {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "tools.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &fixture{db: db, store: logstore.New(db)}
	f.userA = addUser(t, db, "a@example.com")
	f.userB = addUser(t, db, "b@example.com")
	ing := ingest.NewIngester(f.store, ingest.Options{Now: func() time.Time { return sampleClock }})
	dir := "../../samples"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		file, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		_, err = ing.Ingest(context.Background(), f.userA, name, file)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	ingestString(t, ing, f.userB, "b.jsonl", userBLog)
	f.exec = New(f.store, nil)
	return f
}

// userBLog belongs to user B only; its markers must never reach user A.
const userBLog = `{"time":"2026-11-20T09:30:00Z","level":"error","service":"billing-secret","msg":"USER-B-ONLY database password rotated"}
{"time":"2026-11-20T09:31:00Z","level":"info","service":"billing-secret","msg":"USER-B-ONLY healthy"}
`

func ingestString(t testing.TB, ing *ingest.Ingester, userID int64, name, content string) {
	t.Helper()
	if _, err := ing.Ingest(context.Background(), userID, name, stringReader(content)); err != nil {
		t.Fatal(err)
	}
}

func addUser(t testing.TB, db *sql.DB, email string) int64 {
	t.Helper()
	res, err := db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES (?, 'h', 'now')`, email)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// run executes a tool and decodes a successful result into dst.
func (f *fixture) run(t testing.TB, user int64, tool, args string, dst any) Result {
	t.Helper()
	res := f.exec.Execute(context.Background(), user, tool, json.RawMessage(args))
	if res.Err != nil {
		t.Fatalf("%s %s: %v", tool, args, res.Err)
	}
	if len(res.Output) > MaxResultBytes {
		t.Fatalf("%s: %d bytes exceeds the limit", tool, len(res.Output))
	}
	if dst != nil {
		v := reflect.ValueOf(dst).Elem()
		v.Set(reflect.Zero(v.Type())) // json.Unmarshal keeps fields absent from the input
		if err := json.Unmarshal(res.Output, dst); err != nil {
			t.Fatal(err)
		}
	}
	return res
}

// fail executes a tool expecting an error with the given code.
func (f *fixture) fail(t testing.TB, user int64, tool, args, code string) *Error {
	t.Helper()
	res := f.exec.Execute(context.Background(), user, tool, json.RawMessage(args))
	if res.Err == nil || res.Err.Code != code {
		t.Fatalf("%s %s: got %v (output %.200s), want %s", tool, args, res.Err, res.Output, code)
	}
	if res.Output != nil {
		t.Fatalf("%s: output alongside an error", tool)
	}
	return res.Err
}
