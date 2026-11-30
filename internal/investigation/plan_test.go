package investigation

import (
	"strings"
	"testing"
)

// TestHistoryQueryPlans checks that the investigation pages read through
// indexes: the history list walks (user_id, created_at) in order, and a
// thread's turns, tool calls and turn counts use their unique indexes.
func TestHistoryQueryPlans(t *testing.T) {
	db := openDB(t)
	uid := addUser(t, db, "a@example.com")
	plan := func(q string, args ...any) string {
		rows, err := db.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("%v\n%s", err, q)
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
	for name, opts := range map[string]ListOptions{
		"history":           {Limit: 26},
		"history by status": {Status: StatusCompleted, Limit: 26},
		"history search":    {Query: "500 errors", Limit: 26, Offset: 25},
	} {
		q, args := listQuery(uid, opts)
		p := plan(q, args...)
		t.Logf("%s:\n%s", name, p)
		if !strings.Contains(p, "idx_investigations_user_created") || strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("%s does not walk (user_id, created_at):\n%s", name, p)
		}
		// The turn count (and the question search) use the turns' unique index.
		if !strings.Contains(p, "sqlite_autoindex_investigation_turns_1") {
			t.Errorf("%s does not use the turns index:\n%s", name, p)
		}
	}
	for name, c := range map[string]struct{ q, want string }{
		"turns":      {turnsQuery, "sqlite_autoindex_investigation_turns_1"},
		"tool calls": {toolCallsQuery, "sqlite_autoindex_investigation_tool_calls_1"},
		"next seq":   {`SELECT COALESCE(MAX(seq), 0) FROM investigation_tool_calls WHERE investigation_id = ?`, "sqlite_autoindex_investigation_tool_calls_1"},
	} {
		args := []any{1, uid}
		if name == "next seq" {
			args = args[:1]
		}
		p := plan(c.q, args...)
		t.Logf("%s:\n%s", name, p)
		if !strings.Contains(p, c.want) || strings.Contains(p, "TEMP B-TREE") || strings.Contains(p, "SCAN ") {
			t.Errorf("%s:\n%s", name, p)
		}
	}
}
