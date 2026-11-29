package investigation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"logsense/internal/ai"
)

// blocking is a provider that waits until its context ends.
type blocking struct{ started chan struct{} }

func (b *blocking) Name() string  { return "fake" }
func (b *blocking) Model() string { return "blocking" }
func (b *blocking) Send(ctx context.Context, _ ai.Request) (ai.Response, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ai.Response{}, &ai.Error{Kind: ai.KindCanceled, Message: "cancelled"}
}

func waitDone(t *testing.T, s *Service, user, id int64) Investigation {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		inv, err := s.Get(context.Background(), user, id)
		if err != nil {
			t.Fatal(err)
		}
		if inv.Status != StatusRunning {
			return inv
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("investigation did not finish")
	return Investigation{}
}

func TestServiceRunsAndPersists(t *testing.T) {
	e := newEnv(t)
	p := &scripted{steps: []func(ai.Request) (ai.Response, error){
		toolUse("search_logs", `{"query":"timeout","limit":2}`),
		answer(goodAnswer),
	}}
	s := NewService(ServiceOptions{Engine: e.engine(p, 5), Store: e.sql, Timeout: time.Minute})
	id, err := s.Start(context.Background(), e.userA, "  Why are payments failing?  ")
	if err != nil {
		t.Fatal(err)
	}
	inv := waitDone(t, s, e.userA, id)
	if inv.Status != StatusCompleted || inv.Question != "Why are payments failing?" || inv.Model != "fake/scripted-1" ||
		inv.ToolCallCount != 1 || inv.Result != goodAnswer || inv.Meta.ModelCalls != 2 || len(inv.Meta.Citations) != 3 {
		t.Fatalf("%+v", inv)
	}
	calls, err := s.ToolCalls(context.Background(), e.userA, id)
	if err != nil || len(calls) != 1 || calls[0].ToolName != "search_logs" {
		t.Fatalf("calls %+v %v", calls, err)
	}
	// Owner-only: user B cannot read it or its trace, and has no history.
	if _, err := s.Get(context.Background(), e.userB, id); !errors.Is(err, ErrNotFound) {
		t.Fatal("user B read user A's investigation")
	}
	if calls, _ := s.ToolCalls(context.Background(), e.userB, id); len(calls) != 0 {
		t.Fatal("user B read user A's trace")
	}
	if list, _ := s.List(context.Background(), e.userB, ListOptions{Limit: 10}); len(list) != 0 {
		t.Fatal("user B history not empty")
	}
	if list, _ := s.List(context.Background(), e.userA, ListOptions{Limit: 10}); len(list) != 1 {
		t.Fatal("user A history")
	}
}

func TestServiceLimitsAndShutdown(t *testing.T) {
	e := newEnv(t)
	b := &blocking{started: make(chan struct{}, 1)}
	s := NewService(ServiceOptions{Engine: e.engine(b, 5), Store: e.sql, Timeout: time.Minute, MaxConcurrent: 1})
	ctx := context.Background()

	for _, q := range []string{"", "why", strings.Repeat("x", MaxQuestionLength+1), "what\x00happened"} {
		if _, err := s.Start(ctx, e.userA, q); !errors.Is(err, ErrInvalidQuestion) {
			t.Errorf("question %.20q: %v", q, err)
		}
	}
	id, err := s.Start(ctx, e.userA, "What happened at 09:26?")
	if err != nil {
		t.Fatal(err)
	}
	<-b.started
	if _, err := s.Start(ctx, e.userA, "Another question?"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second run for the same user: %v", err)
	}
	if _, err := s.Start(ctx, e.userB, "Another question?"); !errors.Is(err, ErrTooManyRunning) {
		t.Fatalf("global limit: %v", err)
	}

	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.Shutdown(sctx); err != nil {
		t.Fatal(err)
	}
	inv, _ := s.Get(ctx, e.userA, id)
	if inv.Status != StatusFailed || !strings.Contains(inv.Error, "cancelled") {
		t.Fatalf("after shutdown: %+v", inv)
	}
	if _, err := s.Start(ctx, e.userA, "After shutdown?"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("start after shutdown: %v", err)
	}
}

func TestServiceTimeout(t *testing.T) {
	e := newEnv(t)
	b := &blocking{started: make(chan struct{}, 1)}
	s := NewService(ServiceOptions{Engine: e.engine(b, 5), Store: e.sql, Timeout: 50 * time.Millisecond})
	id, err := s.Start(context.Background(), e.userA, "Slow question?")
	if err != nil {
		t.Fatal(err)
	}
	inv := waitDone(t, s, e.userA, id)
	if inv.Status != StatusFailed {
		t.Fatalf("%+v", inv)
	}
}

func TestServiceNotConfigured(t *testing.T) {
	e := newEnv(t)
	s := NewService(ServiceOptions{Store: e.sql})
	if s.Enabled() || s.ModelName() != "" {
		t.Fatal("enabled without an engine")
	}
	if _, err := s.Start(context.Background(), e.userA, "Why errors?"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("%v", err)
	}
}
