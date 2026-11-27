package logstore

import (
	"context"
	"strings"
	"testing"
)

func TestMessagePattern(t *testing.T) {
	cases := map[string]string{
		"timeout after 3012ms":                                "timeout after <n>ms",
		"  charge failed   amount=218.00 currency=USD ":       "charge failed amount=<n> currency=USD",
		"user 4f9c2a1e-8b3d-4c2e-9a7f-1b2c3d4e5f60 not found": "user <uuid> not found",
		"connect to 10.0.0.7:5432 refused":                    "connect to <ip> refused",
		"mail to user25@example.com bounced":                  "mail to <email> bounced",
		"trace 9f86d081884c7d65 failed":                       "trace <hex> failed",
		"cache deadbeefcafe miss":                             "cache deadbeefcafe miss", // no digit: a word, not an ID
		"POST /api/payments 500 30012ms request_id=req-1043":  "POST /api/payments <n> <n>ms request_id=req-<n>",
		"pool exhausted (20/20 connections in use)":           "pool exhausted (<n>/<n> connections in use)",
		"": "",
	}
	for in, want := range cases {
		if got := MessagePattern(in); got != want {
			t.Errorf("MessagePattern(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("x", 500)
	if got := MessagePattern(long); len([]rune(got)) != maxPatternRunes+1 || !strings.HasSuffix(got, "…") {
		t.Errorf("long message not truncated: %d runes", len([]rune(got)))
	}
}

func TestPatternsStoredAndBackfilled(t *testing.T) {
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	write(t, s, uid,
		entry{ts: "2026-11-20T09:00:00Z", level: "ERROR", service: "api", message: "timeout after 31ms"},
		entry{ts: "2026-11-20T09:00:01Z", level: "ERROR", service: "api", message: "timeout after 45ms"},
	)
	var distinct int
	db.QueryRow(`SELECT COUNT(DISTINCT message_pattern) FROM logs WHERE message_pattern IS NOT NULL`).Scan(&distinct)
	if distinct != 1 {
		t.Fatalf("patterns not stored on insert: %d distinct", distinct)
	}

	// Simulate rows written before the column existed.
	db.Exec(`UPDATE logs SET message_pattern = NULL`)
	n, err := s.BackfillMessagePatterns(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("backfill = %d, %v", n, err)
	}
	var missing int
	db.QueryRow(`SELECT COUNT(*) FROM logs WHERE message_pattern IS NULL`).Scan(&missing)
	if missing != 0 {
		t.Fatalf("%d rows still without a pattern", missing)
	}
	if n, _ := s.BackfillMessagePatterns(context.Background()); n != 0 {
		t.Fatalf("second backfill updated %d rows", n)
	}
}

func TestFTSIndexStaysInSync(t *testing.T) {
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	uploadID := write(t, s, uid, entry{ts: "2026-11-20T09:00:00Z", level: "INFO", service: "api", message: "unique-needle-here"})

	count := func() int {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM logs_fts WHERE logs_fts MATCH '"needle"'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 1 {
		t.Fatal("inserted row not indexed")
	}
	if err := s.DiscardRecords(context.Background(), uploadID); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("deleted row still indexed")
	}

	// Cascade deletes (user removed) must also clean the index.
	write(t, s, uid, entry{ts: "2026-11-20T09:00:00Z", level: "INFO", message: "unique-needle-here"})
	if _, err := db.Exec(`DELETE FROM users WHERE id = ?`, uid); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("cascade-deleted row still indexed")
	}
	if _, err := db.Exec(`INSERT INTO logs_fts (logs_fts) VALUES ('integrity-check')`); err != nil {
		t.Fatalf("FTS integrity check: %v", err)
	}
}
