package investigation

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTurnStore(t *testing.T) {
	db := openDB(t)
	s := NewSQLStore(db)
	ctx := context.Background()
	alice, bob := addUser(t, db, "a@example.com"), addUser(t, db, "b@example.com")

	id, turn1, err := s.Create(ctx, alice, "Why 500s?", "m", t0)
	if err != nil {
		t.Fatal(err)
	}
	// No follow-up while the first turn runs.
	if _, _, err := s.AddTurn(ctx, alice, id, "And then?", t0); !errors.Is(err, ErrStillRunning) {
		t.Fatalf("follow-up while running: %v", err)
	}
	s.RecordToolCall(ctx, id, ToolCall{TurnID: turn1, Seq: 1, ToolName: "search_logs", Arguments: "{}", Counted: true, CreatedAt: t0})
	s.Finish(ctx, id, turn1, Outcome{Status: StatusCompleted, Result: "first answer", Meta: ResultMeta{ModelCalls: 2}}, t0.Add(time.Minute))

	// Another user can neither add a turn nor read the turns.
	if _, _, err := s.AddTurn(ctx, bob, id, "Steal?", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob follow-up: %v", err)
	}
	if turns, err := s.Turns(ctx, bob, id); err != nil || len(turns) != 0 {
		t.Fatalf("bob turns: %d %v", len(turns), err)
	}

	turn2, n, err := s.AddTurn(ctx, alice, id, "What happened before?", t0.Add(2*time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("add turn: %d %v", n, err)
	}
	inv, _ := s.Get(ctx, alice, id)
	if inv.Status != StatusRunning || !inv.CompletedAt.IsZero() || inv.TurnCount != 2 || inv.Question != "Why 500s?" {
		t.Fatalf("investigation during follow-up %+v", inv)
	}
	seq, _ := s.NextSeq(ctx, id)
	if seq != 2 {
		t.Fatalf("next seq %d", seq)
	}
	s.RecordToolCall(ctx, id, ToolCall{TurnID: turn2, Seq: seq, ToolName: "get_related_events", Arguments: "{}", Counted: true, CreatedAt: t0})
	s.RecordToolCall(ctx, id, ToolCall{TurnID: turn2, Seq: seq + 1, ToolName: "search_logs", Arguments: "{}", Counted: false, CreatedAt: t0})
	s.Finish(ctx, id, turn2, Outcome{Status: StatusIncomplete, Result: "second answer", Error: "cut"}, t0.Add(3*time.Minute))

	turns, err := s.Turns(ctx, alice, id)
	if err != nil || len(turns) != 2 {
		t.Fatalf("turns %+v %v", turns, err)
	}
	if turns[0].Result != "first answer" || turns[0].ToolCallCount != 1 || turns[0].Meta.ModelCalls != 2 || turns[0].Duration() != time.Minute ||
		turns[1].Number != 2 || turns[1].Status != StatusIncomplete || turns[1].ToolCallCount != 1 || turns[1].Error != "cut" {
		t.Fatalf("turns %+v", turns)
	}
	inv, _ = s.Get(ctx, alice, id)
	if inv.Status != StatusIncomplete || inv.Result != "second answer" || inv.ToolCallCount != 2 {
		t.Fatalf("investigation mirrors latest turn: %+v", inv)
	}
	calls, _ := s.ToolCalls(ctx, alice, id)
	if len(calls) != 3 || calls[0].TurnID != turn1 || calls[1].TurnID != turn2 || calls[2].TurnID != turn2 {
		t.Fatalf("calls %+v", calls)
	}

	// The thread is bounded.
	for i := 3; i <= MaxTurns; i++ {
		tid, _, err := s.AddTurn(ctx, alice, id, "more?", t0)
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		s.Finish(ctx, id, tid, Outcome{Status: StatusCompleted, Result: "x"}, t0)
	}
	if _, _, err := s.AddTurn(ctx, alice, id, "one too many", t0); !errors.Is(err, ErrTooManyTurns) {
		t.Fatalf("over the limit: %v", err)
	}

	// Interrupted follow-ups fail both the turn and the investigation.
	id2, _, _ := s.Create(ctx, alice, "q2", "m", t0)
	if n, err := s.MarkInterrupted(ctx, t0); err != nil || n != 1 {
		t.Fatalf("interrupted %d %v", n, err)
	}
	if turns, _ := s.Turns(ctx, alice, id2); turns[0].Status != StatusFailed || turns[0].CompletedAt.IsZero() {
		t.Fatalf("interrupted turn %+v", turns[0])
	}
}

func TestListFilters(t *testing.T) {
	db := openDB(t)
	s := NewSQLStore(db)
	ctx := context.Background()
	alice, bob := addUser(t, db, "a@example.com"), addUser(t, db, "b@example.com")
	done, dt, _ := s.Create(ctx, alice, "Why HTTP 500 errors?", "m", t0)
	s.Finish(ctx, done, dt, Outcome{Status: StatusCompleted}, t0)
	failed, ft, _ := s.Create(ctx, alice, "Database timeouts 100%_", "m", t0.Add(time.Minute))
	s.Finish(ctx, failed, ft, Outcome{Status: StatusFailed}, t0)
	// A follow-up question is searchable too.
	t2, _, _ := s.AddTurn(ctx, alice, done, "What about auth-service?", t0)
	s.Finish(ctx, done, t2, Outcome{Status: StatusCompleted}, t0)
	s.Create(ctx, bob, "Why HTTP 500 errors?", "m", t0)

	ids := func(opts ListOptions) []int64 {
		list, err := s.List(ctx, alice, opts)
		if err != nil {
			t.Fatal(err)
		}
		var out []int64
		for _, i := range list {
			out = append(out, i.ID)
		}
		return out
	}
	eq := func(name string, got []int64, want ...int64) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %v want %v", name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: got %v want %v", name, got, want)
			}
		}
	}
	eq("all", ids(ListOptions{}), failed, done)
	eq("status", ids(ListOptions{Status: StatusFailed}), failed)
	eq("query", ids(ListOptions{Query: "http 500"}), done)
	eq("follow-up text", ids(ListOptions{Query: "AUTH-SERVICE"}), done)
	eq("wildcards literal", ids(ListOptions{Query: "100%_"}), failed)
	eq("wildcard not matching", ids(ListOptions{Query: "%"}), failed)
	eq("none", ids(ListOptions{Query: "nothing like this"}))
	eq("limit", ids(ListOptions{Limit: 1}), failed)
	if ParseStatus("completed") != StatusCompleted || ParseStatus("bogus") != "" {
		t.Fatal("ParseStatus")
	}
}
