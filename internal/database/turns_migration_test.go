package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestTurnsMigrationFromPhase4Data applies migrations up to 0004, stores
// investigations the way the Phase 4 code did, then applies 0005 and checks
// that every investigation became a one-turn thread with its tool calls
// linked to that turn.
func TestTurnsMigrationFromPhase4Data(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn(filepath.Join(t.TempDir(), "p4.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	all, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	var upTo4 []Migration
	for _, m := range all {
		if m.Version <= 4 {
			upTo4 = append(upTo4, m)
		}
	}
	if err := apply(ctx, db, upTo4); err != nil {
		t.Fatal(err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO users (id, email, password_hash, created_at) VALUES (1, 'a@b.co', 'h', 'now')`)
	mustExec(`INSERT INTO investigations (id, user_id, question, status, result, result_meta, model, tool_call_count, created_at, completed_at)
		VALUES (10, 1, 'Why 500s?', 'completed', '## Summary\nok', '{"model_calls":2}', 'anthropic/x', 2, '2026-11-20T09:00:00.000000000Z', '2026-11-20T09:01:00.000000000Z')`)
	mustExec(`INSERT INTO investigations (id, user_id, question, status, model, error, created_at, completed_at)
		VALUES (11, 1, 'Failed one', 'failed', 'anthropic/x', 'boom', '2026-11-20T10:00:00.000000000Z', '2026-11-20T10:00:05.000000000Z')`)
	for seq := 1; seq <= 2; seq++ {
		mustExec(`INSERT INTO investigation_tool_calls (investigation_id, seq, tool_name, arguments, created_at) VALUES (10, ?, 'search_logs', '{}', 'now')`, seq)
	}

	if err := apply(ctx, db, all); err != nil {
		t.Fatalf("migrate to latest: %v", err)
	}

	type turn struct {
		inv, number, calls int
		question, status   string
		result, errText    sql.NullString
	}
	rows, err := db.Query(`SELECT investigation_id, turn_number, question, status, result, error, tool_call_count FROM investigation_turns ORDER BY investigation_id`)
	if err != nil {
		t.Fatal(err)
	}
	var turns []turn
	for rows.Next() {
		var x turn
		if err := rows.Scan(&x.inv, &x.number, &x.question, &x.status, &x.result, &x.errText, &x.calls); err != nil {
			t.Fatal(err)
		}
		turns = append(turns, x)
	}
	rows.Close()
	if len(turns) != 2 ||
		turns[0].inv != 10 || turns[0].number != 1 || turns[0].question != "Why 500s?" || turns[0].status != "completed" ||
		turns[0].result.String != `## Summary\nok` || turns[0].calls != 2 ||
		turns[1].inv != 11 || turns[1].status != "failed" || turns[1].errText.String != "boom" {
		t.Fatalf("turns %+v", turns)
	}
	var unlinked, linked int
	db.QueryRow(`SELECT COUNT(*) FROM investigation_tool_calls WHERE turn_id IS NULL`).Scan(&unlinked)
	db.QueryRow(`SELECT COUNT(*) FROM investigation_tool_calls c JOIN investigation_turns t ON t.id = c.turn_id
		WHERE t.investigation_id = 10 AND t.turn_number = 1`).Scan(&linked)
	if unlinked != 0 || linked != 2 {
		t.Fatalf("tool calls: %d unlinked, %d linked to turn 1", unlinked, linked)
	}
	// Deleting an investigation removes its turns too.
	mustExec(`PRAGMA foreign_keys = ON`)
	mustExec(`DELETE FROM investigations WHERE id = 10`)
	var left int
	db.QueryRow(`SELECT COUNT(*) FROM investigation_turns WHERE investigation_id = 10`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d turns survived the cascade", left)
	}
}
