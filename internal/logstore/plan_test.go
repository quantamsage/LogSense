package logstore

import (
	"database/sql"
	"regexp"
	"strings"
	"testing"
	"time"
)

// queryPlan returns SQLite's EXPLAIN QUERY PLAN lines for query.
func queryPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, "\n")
}

// fullScan matches a plan step that reads a whole table without an index
// ("SCAN l" or "SCAN logs"), as opposed to "SCAN l USING INDEX ...".
var fullScan = regexp.MustCompile(`(?m)^SCAN (l|logs|u|log_uploads|pe|parse_errors)$`)

// TestDashboardAndExplorerQueryPlans checks that the dashboard aggregates,
// the explorer and the upload pages read through indexes. The SELECTs below
// mirror the ones in dashboard.go, query.go and store.go with the same
// WHERE clauses (built by Filter.where).
func TestDashboardAndExplorerQueryPlans(t *testing.T) {
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	loadSamples(t, s, uid)
	base := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	errorsInRange := mustNorm(t, Filter{Levels: []string{"ERROR", "FATAL"}, Start: base, End: base.Add(time.Hour)})
	errorsOnly := mustNorm(t, Filter{Levels: []string{"ERROR", "FATAL"}})

	type check struct {
		name, query string
		args        []any
		want        string // substring the plan must contain
		noTemp      bool   // the ORDER BY must come from an index
	}
	with := func(f Filter, sel, tail string) (string, []any) {
		where, args := f.where(uid)
		return sel + " WHERE " + where + " " + tail, args
	}
	var checks []check
	add := func(name string, f Filter, sel, tail, want string, noTemp bool, extra ...any) {
		q, args := with(f, sel, tail)
		checks = append(checks, check{name, q, append(args, extra...), want, noTemp})
	}
	add("level counts (all)", Filter{}, `SELECT COALESCE(l.level, ''), COUNT(*), SUM(l.timestamp IS NULL) FROM logs l`, `GROUP BY l.level`,
		"idx_logs_user_level_time", false)
	add("level counts (range)", mustNorm(t, Filter{Start: base, End: base.Add(time.Hour)}),
		`SELECT COALESCE(l.level, ''), COUNT(*), SUM(l.timestamp IS NULL) FROM logs l`, `GROUP BY l.level`, "USING", false)
	add("error series", errorsInRange, `SELECT substr(l.timestamp, 1, 16) AS bucket, COUNT(*) FROM logs l`, `GROUP BY bucket ORDER BY bucket`,
		"idx_logs_user_level_time", false)
	add("top error services", errorsOnly, `SELECT COALESCE(l.service, '') AS svc, COUNT(*) AS errors FROM logs l`,
		`GROUP BY svc HAVING errors > 0 ORDER BY errors DESC, svc LIMIT ?`, "idx_logs_user_level_time", false, 8)
	add("top error messages", errorsOnly, `SELECT COALESCE(l.message_pattern, l.message) AS pattern, COUNT(*) FROM logs l`,
		`GROUP BY pattern`, "idx_logs_user_level_time", false)
	// Walks the user's entries newest first and stops after 10 errors.
	add("recent critical errors", errorsOnly, `SELECT l.id FROM logs l`, `ORDER BY l.timestamp DESC, l.id DESC LIMIT 10`,
		"idx_logs_user_timestamp", true)
	add("explorer page", Filter{}, `SELECT l.id FROM logs l`, `ORDER BY l.timestamp DESC, l.id DESC LIMIT 51`, "idx_logs_user_timestamp", true)
	add("explorer by upload", Filter{UploadID: 1}, `SELECT l.id FROM logs l`, `ORDER BY l.timestamp DESC, l.id DESC LIMIT 51`,
		"idx_logs_user_upload_time", true)
	add("explorer by component", Filter{Component: "pool"}, `SELECT l.id FROM logs l`, `ORDER BY l.timestamp DESC, l.id DESC LIMIT 51`,
		"idx_logs_user_component_time", true)
	add("explorer by level", mustNorm(t, Filter{Levels: []string{"WARN"}}), `SELECT l.id FROM logs l`,
		`ORDER BY l.timestamp DESC, l.id DESC LIMIT 51`, "idx_logs_user_level_time", true)
	checks = append(checks,
		check{"data span", `SELECT MIN(timestamp), MAX(timestamp) FROM logs WHERE user_id = ? AND timestamp IS NOT NULL`, []any{uid}, "idx_logs_user_timestamp", false},
		check{"services", `SELECT DISTINCT service FROM logs WHERE user_id = ? AND service IS NOT NULL ORDER BY service LIMIT ?`, []any{uid, 500}, "idx_logs_user_service_time", true},
		check{"entries by id", `SELECT l.id FROM logs l WHERE +l.user_id = ? AND l.id IN (?, ?, ?)`, []any{uid, 1, 2, 3}, "INTEGER PRIMARY KEY", false},
		check{"upload history", `SELECT id FROM log_uploads WHERE user_id = ? ORDER BY uploaded_at DESC, id DESC LIMIT ? OFFSET ?`, []any{uid, 26, 0}, "idx_log_uploads_user_uploaded", true},
		check{"upload preview", `SELECT id FROM logs WHERE upload_id = ? AND user_id = ? ORDER BY line_number LIMIT ?`, []any{1, uid, 20}, "idx_logs_upload_id", true},
		check{"parse errors", `SELECT pe.line_number FROM parse_errors pe JOIN log_uploads u ON u.id = pe.upload_id
			WHERE pe.upload_id = ? AND u.user_id = ? ORDER BY pe.line_number, pe.id LIMIT ? OFFSET ?`, []any{1, uid, 50, 0}, "idx_parse_errors_upload", true},
		check{"delete upload cascade", `SELECT id FROM logs WHERE upload_id = ?`, []any{1}, "idx_logs_upload_id", false},
	)
	for _, c := range checks {
		p := queryPlan(t, db, c.query, c.args...)
		t.Logf("%s:\n%s", c.name, p)
		if fullScan.MatchString(p) {
			t.Errorf("%s scans a whole table:\n%s", c.name, p)
		}
		if !strings.Contains(p, c.want) {
			t.Errorf("%s does not use %s:\n%s", c.name, c.want, p)
		}
		if c.noTemp && strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("%s sorts in a temporary B-tree instead of reading an index in order:\n%s", c.name, p)
		}
	}
}
