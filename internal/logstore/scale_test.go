package logstore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"logsense/internal/ingest"
)

// TestSearchAtScale stores 100,000 entries and checks that searching, paging
// and counting stay fast, and that the planner uses the intended indexes.
func TestSearchAtScale(t *testing.T) {
	if testing.Short() {
		t.Skip("scale test")
	}
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	other := addUser(t, db, "b@example.com")
	ctx := context.Background()

	const n = 100_000
	services := []string{"api-gateway", "auth-service", "payment-service", "database-service", "notification-service"}
	base := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	start := time.Now()
	for _, user := range []int64{uid, other} {
		uploadID, _ := s.CreateUpload(ctx, user, "big.log", "text", sampleClock)
		for off := 0; off < n/2; off += 5000 {
			var b ingest.Batch
			for i := off; i < off+5000; i++ {
				lvl := "INFO"
				msg := fmt.Sprintf("request %d handled in %dms", i, i%300)
				if i%97 == 0 {
					lvl, msg = "ERROR", fmt.Sprintf("upstream timeout request_id=req-%d", i)
				}
				b.Entries = append(b.Entries, ingest.Entry{
					LineNumber: i + 1, Timestamp: base.Add(time.Duration(i) * time.Second), Level: lvl,
					Message: msg, Service: services[i%len(services)], Raw: msg, Structured: true,
				})
			}
			if err := s.WriteBatch(ctx, uploadID, user, b, sampleClock); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Logf("stored %d rows in %v", n, time.Since(start))

	timed := func(name string, fn func() error) {
		t.Helper()
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		d := time.Since(start)
		t.Logf("%-32s %v", name, d)
		if d > 3*time.Second {
			t.Errorf("%s took %v", name, d)
		}
	}

	var page Page
	timed("search rare term (FTS)", func() (err error) {
		page, err = s.SearchLogs(ctx, uid, mustNorm(t, Filter{Query: "req-49470"}), PageRequest{})
		if err == nil && len(page.Entries) != 1 {
			err = fmt.Errorf("got %d entries", len(page.Entries))
		}
		return
	})
	timed("search common term (FTS)", func() (err error) {
		page, err = s.SearchLogs(ctx, uid, mustNorm(t, Filter{Query: "timeout"}), PageRequest{Limit: 50})
		if err == nil && len(page.Entries) != 50 {
			err = fmt.Errorf("got %d entries", len(page.Entries))
		}
		return
	})
	timed("count common term", func() error {
		c, err := s.CountLogs(ctx, uid, mustNorm(t, Filter{Query: "timeout"}))
		if err == nil && c != int64((n/2+96)/97) {
			return fmt.Errorf("count %d", c)
		}
		return err
	})
	timed("short query (LIKE)", func() (err error) {
		_, err = s.SearchLogs(ctx, uid, mustNorm(t, Filter{Query: "ms"}), PageRequest{})
		return
	})
	timed("deep page (keyset)", func() error {
		c := Cursor{Timestamp: base.Add(1000 * time.Second), ID: 1001}
		p, err := s.SearchLogs(ctx, uid, Filter{}, PageRequest{After: &c})
		if err == nil && len(p.Entries) != DefaultPageSize {
			return fmt.Errorf("got %d", len(p.Entries))
		}
		return err
	})
	timed("errors by service + range", func() (err error) {
		_, err = s.SearchLogs(ctx, uid, mustNorm(t, Filter{Levels: []string{"ERROR"}, Service: "payment-service",
			Start: base, End: base.Add(6 * time.Hour)}), PageRequest{})
		return
	})

	// Dashboard aggregates over all of the user's 50,000 entries.
	timed("dashboard level counts", func() error {
		c, err := s.CountByLevel(ctx, uid, Filter{})
		if err == nil && c.Total != n/2 {
			return fmt.Errorf("total %d", c.Total)
		}
		return err
	})
	errs := mustNorm(t, Filter{Levels: []string{"ERROR", "FATAL"}})
	timed("dashboard error series (hourly)", func() error {
		_, err := s.ErrorSeries(ctx, uid, errs, Hour, base, base.Add(14*time.Hour))
		return err
	})
	timed("dashboard top error services", func() error {
		_, err := s.TopErrorServices(ctx, uid, errs, 8)
		return err
	})
	timed("dashboard top error messages", func() error {
		_, err := s.TopErrorMessages(ctx, uid, errs, 8)
		return err
	})
	timed("dashboard recent errors", func() error {
		_, err := s.RecentErrors(ctx, uid, errs, 10)
		return err
	})
	timed("entries by id (500 IDs)", func() error {
		ids := make([]int64, 500)
		for i := range ids {
			ids[i] = int64(i*90 + 1)
		}
		got, err := s.EntriesByID(ctx, uid, ids)
		if err == nil && len(got) != 500 {
			return fmt.Errorf("got %d", len(got))
		}
		return err
	})

	// Query plans: the search uses the FTS index, browsing uses the
	// (user_id, timestamp) index for ordering instead of sorting all rows.
	plan := func(f Filter) string {
		where, args := mustNorm(t, f).where(uid)
		rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT l.id FROM logs l WHERE `+where+
			` ORDER BY l.timestamp DESC, l.id DESC LIMIT 51`, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			rows.Scan(&id, &parent, &unused, &detail)
			lines = append(lines, detail)
		}
		return strings.Join(lines, "\n")
	}
	if p := plan(Filter{Query: "timeout"}); !strings.Contains(p, "VIRTUAL TABLE INDEX") {
		t.Errorf("search does not use the FTS index:\n%s", p)
	}
	if p := plan(Filter{}); !strings.Contains(p, "idx_logs_user_timestamp") || strings.Contains(p, "TEMP B-TREE") {
		t.Errorf("browsing does not walk the timestamp index:\n%s", p)
	}
	if p := plan(Filter{Service: "api-gateway"}); !strings.Contains(p, "idx_logs_user_service_time") {
		t.Errorf("service filter does not use its index:\n%s", p)
	}
}
