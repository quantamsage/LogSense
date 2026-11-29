package investigation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"logsense/internal/database"
)

var t0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func openDB(t testing.TB) *sql.DB {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "inv.db"))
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

func TestStoreLifecycleAndOwnership(t *testing.T) {
	db := openDB(t)
	s := NewSQLStore(db)
	ctx := context.Background()
	alice, bob := addUser(t, db, "a@example.com"), addUser(t, db, "b@example.com")

	id, turnID, err := s.Create(ctx, alice, "Why 500s?", "anthropic/claude-opus-5-5", t0)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := s.Get(ctx, alice, id)
	if err != nil || inv.Status != StatusRunning || inv.Question != "Why 500s?" || !inv.CompletedAt.IsZero() {
		t.Fatalf("created %+v %v", inv, err)
	}
	if _, err := s.Get(ctx, bob, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user's investigation: %v", err)
	}

	calls := []ToolCall{
		{Seq: 1, ToolName: "search_logs", Arguments: `{"query":"500"}`, Result: `{"matched_total":3}`, ResultBytes: 19, Summary: "3 of 3", Counted: true, Duration: 12 * time.Millisecond, CreatedAt: t0},
		{Seq: 2, ToolName: "get_log_details", Arguments: `{"log_id":9}`, Error: "not_found: no log entry with that id exists", Summary: "not_found", Counted: true, CreatedAt: t0},
		{Seq: 3, ToolName: "search_logs", Arguments: `{}`, Error: "limit_reached: not executed", Counted: false, CreatedAt: t0},
	}
	for _, c := range calls {
		if err := s.RecordToolCall(ctx, id, c); err != nil {
			t.Fatal(err)
		}
	}
	// Sequence numbers are unique per investigation.
	if err := s.RecordToolCall(ctx, id, calls[0]); err == nil {
		t.Fatal("duplicate seq accepted")
	}
	got, err := s.ToolCalls(ctx, alice, id)
	if err != nil || len(got) != 3 || got[0].Duration != 12*time.Millisecond || got[1].Error == "" || got[2].Counted || got[0].Result != `{"matched_total":3}` {
		t.Fatalf("tool calls %+v %v", got, err)
	}
	if other, err := s.ToolCalls(ctx, bob, id); err != nil || len(other) != 0 {
		t.Fatalf("bob sees %d tool calls (%v)", len(other), err)
	}

	meta := ResultMeta{Citations: []Citation{{LogID: 9, Status: CitationVerified}, {LogID: 77, Status: CitationUnknown}}, StopReason: "final_answer", ModelCalls: 3}
	if err := s.Finish(ctx, id, turnID, Outcome{Status: StatusCompleted, Result: "## Summary\nok", Meta: meta}, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	inv, _ = s.Get(ctx, alice, id)
	if inv.Status != StatusCompleted || inv.ToolCallCount != 2 || inv.Result != "## Summary\nok" || inv.Duration() != time.Minute ||
		len(inv.Meta.Citations) != 2 || len(inv.Meta.Flagged()) != 1 || !inv.Meta.Verified()[9] {
		t.Fatalf("finished %+v", inv)
	}
	// A finished investigation is never overwritten.
	s.Finish(ctx, id, turnID, Outcome{Status: StatusFailed, Error: "late"}, t0.Add(2*time.Minute))
	if inv, _ = s.Get(ctx, alice, id); inv.Status != StatusCompleted {
		t.Fatal("finish overwrote a finished investigation")
	}

	// History is per user, newest first.
	id2, _, _ := s.Create(ctx, alice, "second", "m", t0.Add(time.Hour))
	s.Create(ctx, bob, "bob's", "m", t0)
	list, err := s.List(ctx, alice, ListOptions{Limit: 10})
	if err != nil || len(list) != 2 || list[0].ID != id2 || list[1].ID != id {
		t.Fatalf("list %+v %v", list, err)
	}

	// Deleting the user removes investigations and their traces.
	if _, err := db.Exec(`DELETE FROM users WHERE id = ?`, alice); err != nil {
		t.Fatal(err)
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM investigation_tool_calls`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d tool calls survived the cascade", n)
	}
}

func TestStoreConstraints(t *testing.T) {
	db := openDB(t)
	uid := addUser(t, db, "a@example.com")
	for _, q := range []string{
		`INSERT INTO investigations (user_id, question, status, model, created_at) VALUES (` + itoa(uid) + `, 'q', 'bogus', 'm', 'now')`,
		`INSERT INTO investigations (user_id, question, status, model, created_at) VALUES (` + itoa(uid) + `, '', 'running', 'm', 'now')`,
		`INSERT INTO investigations (user_id, question, status, model, created_at, completed_at) VALUES (` + itoa(uid) + `, 'q', 'running', 'm', 'now', 'now')`,
		`INSERT INTO investigations (user_id, question, status, model, created_at) VALUES (` + itoa(uid) + `, 'q', 'completed', 'm', 'now')`,
		`INSERT INTO investigations (user_id, question, status, model, created_at, result_meta) VALUES (` + itoa(uid) + `, 'q', 'running', 'm', 'now', '{bad')`,
		`INSERT INTO investigations (user_id, question, status, model, created_at) VALUES (999, 'q', 'running', 'm', 'now')`,
	} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	s := NewSQLStore(db)
	id, _, _ := s.Create(context.Background(), uid, "q", "m", t0)
	if err := s.RecordToolCall(context.Background(), id, ToolCall{Seq: 1, ToolName: "x", Arguments: "{not json", CreatedAt: t0}); err == nil {
		t.Error("invalid arguments JSON accepted")
	}
	if err := s.RecordToolCall(context.Background(), 12345, ToolCall{Seq: 1, ToolName: "x", Arguments: "{}", CreatedAt: t0}); err == nil {
		t.Error("tool call for a missing investigation accepted")
	}
}

func TestMarkInterrupted(t *testing.T) {
	db := openDB(t)
	s := NewSQLStore(db)
	uid := addUser(t, db, "a@example.com")
	running, _, _ := s.Create(context.Background(), uid, "q1", "m", t0)
	done, doneTurn, _ := s.Create(context.Background(), uid, "q2", "m", t0)
	s.Finish(context.Background(), done, doneTurn, Outcome{Status: StatusCompleted, Result: "r"}, t0)
	n, err := s.MarkInterrupted(context.Background(), t0.Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("marked %d (%v)", n, err)
	}
	inv, _ := s.Get(context.Background(), uid, running)
	if inv.Status != StatusFailed || !strings.Contains(inv.Error, "interrupted") || inv.CompletedAt.IsZero() {
		t.Fatalf("interrupted %+v", inv)
	}
	if inv, _ = s.Get(context.Background(), uid, done); inv.Status != StatusCompleted {
		t.Fatal("finished investigation changed")
	}
}

func TestStoredArgumentsAndResults(t *testing.T) {
	if got := storedArguments(json.RawMessage(` {"a":1} `)); got != `{"a":1}` {
		t.Errorf("valid: %s", got)
	}
	if got := storedArguments(nil); got != `{}` {
		t.Errorf("empty: %s", got)
	}
	got := storedArguments(json.RawMessage(`{"a":`))
	if !json.Valid([]byte(got)) || !strings.Contains(got, "invalid_json") {
		t.Errorf("invalid: %s", got)
	}
	big := `{"q":"` + strings.Repeat("x", maxStoredArguments) + `"}`
	if got := storedArguments(json.RawMessage(big)); !json.Valid([]byte(got)) || !strings.Contains(got, "truncated_arguments") || len(got) > 3000 {
		t.Errorf("big: %d bytes", len(got))
	}
	res, cut := storedResult(json.RawMessage(`{"x":"` + strings.Repeat("y", maxStoredResult) + `"}`))
	if !cut || !json.Valid([]byte(res)) || len(res) > 5000 {
		t.Errorf("big result: %d bytes, cut %v", len(res), cut)
	}
	if clipText("héllo", 2) != "h…" {
		t.Errorf("clip: %q", clipText("héllo", 2))
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
