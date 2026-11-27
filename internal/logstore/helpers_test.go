package logstore

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"logsense/internal/database"
	"logsense/internal/ingest"
)

// sampleClock is the fixed "now" used when loading the sample files, so the
// syslog lines (which carry no year) always land in 2026.
var sampleClock = time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)

func openDB(t testing.TB) *sql.DB {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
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

// loadSamples ingests every file in samples/ for userID.
func loadSamples(t testing.TB, s *Store, userID int64) {
	t.Helper()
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
	ing := ingest.NewIngester(s, ingest.Options{Now: func() time.Time { return sampleClock }})
	for _, name := range names {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		_, err = ing.Ingest(context.Background(), userID, name, f)
		f.Close()
		if err != nil {
			t.Fatalf("ingest %s: %v", name, err)
		}
	}
}

// entry builds an ingest.Entry for direct WriteBatch calls.
type entry struct {
	ts        string // RFC 3339 or "" for none
	level     string
	service   string
	component string
	message   string
	raw       string
}

// write stores entries for userID in a new upload and returns the upload ID.
func write(t testing.TB, s *Store, userID int64, entries ...entry) int64 {
	t.Helper()
	ctx := context.Background()
	uploadID, err := s.CreateUpload(ctx, userID, "test.log", "text", sampleClock)
	if err != nil {
		t.Fatal(err)
	}
	var b ingest.Batch
	for i, e := range entries {
		var ts time.Time
		if e.ts != "" {
			ts, err = time.Parse(time.RFC3339Nano, e.ts)
			if err != nil {
				t.Fatal(err)
			}
		}
		raw := e.raw
		if raw == "" {
			raw = fmt.Sprintf("%s %s [%s] %s", e.ts, e.level, e.service, e.message)
		}
		b.Entries = append(b.Entries, ingest.Entry{
			LineNumber: i + 1, Timestamp: ts, Level: e.level, Message: e.message,
			Service: e.service, Component: e.component, Raw: raw, Structured: true,
		})
	}
	if err := s.WriteBatch(ctx, uploadID, userID, b, sampleClock); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishUpload(ctx, uploadID, ingest.StatusCompleted, "", 1, sampleClock); err != nil {
		t.Fatal(err)
	}
	return uploadID
}
