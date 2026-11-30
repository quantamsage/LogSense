package incident

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"logsense/internal/database"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "incident.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// seedUsers creates users 1 and 2, each with one completed investigation
// (IDs 10 and 20).
func seedUsers(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, u := range []int64{1, 2} {
		mustExec(t, db, `INSERT INTO users (id, email, password_hash, created_at) VALUES (?, ?, 'h', 'now')`, u, []string{"", "a@x.io", "b@x.io"}[u])
		mustExec(t, db, `INSERT INTO investigations (id, user_id, question, status, model, created_at, completed_at)
			VALUES (?, ?, 'Why errors?', 'completed', 'fake/m', '2026-11-20T10:00:00.000000Z', '2026-11-20T10:01:00.000000Z')`, u*10, u)
	}
}

func TestStoreCreateGetListAndIsolation(t *testing.T) {
	db := openDB(t)
	seedUsers(t, db)
	s := NewStore(db)
	ctx := context.Background()
	at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	r := Report{Title: "DB pool exhaustion", Confidence: ConfidenceMedium, LogEvidence: []LogEvidence{{LogID: 5, Description: "timeout"}}}

	id, err := s.Create(ctx, 1, 10, r, []string{"removed log 9"}, "fake/m", at)
	if err != nil || id <= 0 {
		t.Fatalf("create: %d %v", id, err)
	}
	got, err := s.Get(ctx, 1, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != r.Title || got.Report.LogEvidence[0].LogID != 5 || got.Warnings[0] != "removed log 9" ||
		got.Question != "Why errors?" || !got.CreatedAt.Equal(at) || got.InvestigationID != 10 {
		t.Fatalf("got %+v", got)
	}

	// Another user can neither read it nor attach a report to user 1's investigation.
	if _, err := s.Get(ctx, 2, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user get: %v", err)
	}
	if _, err := s.Create(ctx, 2, 10, r, nil, "fake/m", at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("create on other user's investigation: %v", err)
	}
	if list, _, err := s.List(ctx, 2, 10, 0); err != nil || len(list) != 0 {
		t.Fatalf("other user list: %v %v", list, err)
	}
	if list, err := s.ForInvestigation(ctx, 2, 10); err != nil || len(list) != 0 {
		t.Fatalf("other user ForInvestigation: %v %v", list, err)
	}

	// The cap holds per investigation.
	for i := 1; i < MaxReportsPerInvestigation; i++ {
		if _, err := s.Create(ctx, 1, 10, r, nil, "fake/m", at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Create(ctx, 1, 10, r, nil, "fake/m", at); !errors.Is(err, ErrReportLimit) {
		t.Fatalf("over the cap: %v", err)
	}

	// Pagination, newest first.
	page, more, err := s.List(ctx, 1, 2, 0)
	if err != nil || len(page) != 2 || !more || !page[0].CreatedAt.After(page[1].CreatedAt) {
		t.Fatalf("page 1: %d %v %v", len(page), more, err)
	}
	page, more, err = s.List(ctx, 1, 2, 2)
	if err != nil || len(page) != 1 || more {
		t.Fatalf("page 2: %d %v %v", len(page), more, err)
	}
	if list, err := s.ForInvestigation(ctx, 1, 10); err != nil || len(list) != MaxReportsPerInvestigation {
		t.Fatalf("ForInvestigation: %d %v", len(list), err)
	}
}

func TestReportsCascadeWithInvestigationButNotWithLogs(t *testing.T) {
	db := openDB(t)
	seedUsers(t, db)
	s := NewStore(db)
	ctx := context.Background()
	id, err := s.Create(ctx, 1, 10, Report{Title: "x"}, nil, "fake/m", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Deleting log data leaves the report (it is a snapshot).
	mustExec(t, db, `INSERT INTO log_uploads (id, user_id, filename, format, uploaded_at) VALUES (1, 1, 'a.log', 'text', 'now')`)
	mustExec(t, db, `DELETE FROM log_uploads WHERE id = 1`)
	if _, err := s.Get(ctx, 1, id); err != nil {
		t.Fatalf("report gone after upload delete: %v", err)
	}
	mustExec(t, db, `DELETE FROM investigations WHERE id = 10`)
	if _, err := s.Get(ctx, 1, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("report survived its investigation: %v", err)
	}
}
