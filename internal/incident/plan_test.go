package incident

import (
	"strings"
	"testing"
)

// TestReportQueryPlans checks the reports list, an investigation's reports
// and the capped insert read through indexes.
func TestReportQueryPlans(t *testing.T) {
	db := openDB(t)
	seedUsers(t, db)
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
	for name, c := range map[string]struct {
		q    string
		args []any
		want string
	}{
		"list":              {listQuery, []any{1, 26, 0}, "idx_incident_reports_user_created"},
		"for investigation": {forInvestigationQuery, []any{10, 1}, "idx_incident_reports_investigation"},
		"create (cap)":      {createQuery, []any{"t", "{}", "[]", "m", "now", 10, 1, MaxReportsPerInvestigation}, "idx_incident_reports_investigation"},
	} {
		p := plan(c.q, c.args...)
		t.Logf("%s:\n%s", name, p)
		if !strings.Contains(p, c.want) || strings.Contains(p, "TEMP B-TREE") || strings.Contains(p, "SCAN r") {
			t.Errorf("%s:\n%s", name, p)
		}
	}
}
