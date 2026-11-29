package investigation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Service errors; their messages are safe to show to users.
var (
	ErrNotConfigured   = errors.New("AI investigations are not configured")
	ErrBusy            = errors.New("you already have an investigation running; wait for it to finish")
	ErrTooManyRunning  = errors.New("too many investigations are running right now; try again shortly")
	ErrInvalidQuestion = errors.New("invalid question")
	ErrShuttingDown    = errors.New("the server is shutting down")
)

// Question length limits (characters).
const (
	MinQuestionLength = 5
	MaxQuestionLength = 2000
)

// ServiceOptions configures a Service.
type ServiceOptions struct {
	// Engine is nil when no AI provider is configured.
	Engine *Engine
	Store  *SQLStore
	// Timeout bounds one whole investigation.
	Timeout time.Duration
	// MaxConcurrent bounds investigations running at once across all users
	// (default 4). Each user may run one at a time.
	MaxConcurrent int
	Logger        *slog.Logger
	Now           func() time.Time
}

// Service runs investigations in the background and reads them back. A POST
// creates the investigation and returns at once; the page polls with a meta
// refresh until the status leaves "running". This keeps model latency (often
// over a minute for a multi-step investigation) away from the HTTP write
// timeout.
type Service struct {
	opts    ServiceOptions
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	mu      sync.Mutex
	running map[int64]int64 // user ID → investigation ID
	closed  bool
}

// NewService returns a Service.
func NewService(opts ServiceOptions) *Service {
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 4
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Minute
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{opts: opts, ctx: ctx, cancel: cancel, running: map[int64]int64{}}
}

// Enabled reports whether investigations can be started.
func (s *Service) Enabled() bool { return s.opts.Engine != nil }

// ModelName is the provider/model new investigations use ("" when disabled).
func (s *Service) ModelName() string {
	if s.opts.Engine == nil {
		return ""
	}
	return s.opts.Engine.ModelName()
}

// Timeout is the per-investigation time limit.
func (s *Service) Timeout() time.Duration { return s.opts.Timeout }

// ValidateQuestion trims and checks a question.
func ValidateQuestion(q string) (string, error) {
	q = strings.TrimSpace(strings.ToValidUTF8(q, "�"))
	n := utf8.RuneCountInString(q)
	switch {
	case n < MinQuestionLength:
		return "", fmt.Errorf("%w: ask a question of at least %d characters", ErrInvalidQuestion, MinQuestionLength)
	case n > MaxQuestionLength:
		return "", fmt.Errorf("%w: questions are limited to %d characters", ErrInvalidQuestion, MaxQuestionLength)
	case strings.ContainsRune(q, 0):
		return "", fmt.Errorf("%w: the question contains an invalid character", ErrInvalidQuestion)
	}
	return q, nil
}

// Start validates the question, stores a running investigation and runs it
// in the background. It returns the new investigation's ID.
func (s *Service) Start(ctx context.Context, userID int64, question string) (int64, error) {
	if s.opts.Engine == nil {
		return 0, ErrNotConfigured
	}
	q, err := ValidateQuestion(question)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return 0, ErrShuttingDown
	case s.running[userID] != 0:
		return 0, ErrBusy
	case len(s.running) >= s.opts.MaxConcurrent:
		return 0, ErrTooManyRunning
	}
	id, turnID, err := s.opts.Store.Create(ctx, userID, q, s.opts.Engine.ModelName(), s.opts.Now())
	if err != nil {
		return 0, err
	}
	s.running[userID] = id
	s.wg.Add(1)
	go s.run(TurnInput{UserID: userID, InvestigationID: id, TurnID: turnID, Question: q, FirstSeq: 1})
	return id, nil
}

// FollowUp asks a follow-up question in an investigation owned by userID and
// runs it in the background. The new turn sees a bounded summary of the
// earlier turns and gets its own tool-call budget. It returns the turn
// number.
func (s *Service) FollowUp(ctx context.Context, userID, invID int64, question string) (int, error) {
	if s.opts.Engine == nil {
		return 0, ErrNotConfigured
	}
	q, err := ValidateQuestion(question)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return 0, ErrShuttingDown
	case s.running[userID] != 0:
		return 0, ErrBusy
	case len(s.running) >= s.opts.MaxConcurrent:
		return 0, ErrTooManyRunning
	}
	turnID, number, err := s.opts.Store.AddTurn(ctx, userID, invID, q, s.opts.Now())
	if err != nil {
		return 0, err
	}
	in := TurnInput{UserID: userID, InvestigationID: invID, TurnID: turnID, Question: q}
	turns, err := s.opts.Store.Turns(ctx, userID, invID)
	if err == nil {
		in.FirstSeq, err = s.opts.Store.NextSeq(ctx, invID)
	}
	if err != nil {
		// Do not leave the new turn running.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.opts.Store.Finish(fctx, invID, turnID, Outcome{Status: StatusFailed, Error: "The follow-up could not be started."}, s.opts.Now())
		return 0, err
	}
	for _, t := range turns {
		if t.ID == turnID {
			continue
		}
		in.Prior = append(in.Prior, PriorTurn{Number: t.Number, Question: t.Question, Status: t.Status, Answer: t.Result,
			EvidenceIDs: t.Meta.VerifiedIDs()})
	}
	s.running[userID] = invID
	s.wg.Add(1)
	go s.run(in)
	return number, nil
}

func (s *Service) run(in TurnInput) {
	userID, id := in.UserID, in.InvestigationID
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.running, userID)
		s.mu.Unlock()
	}()
	var outcome Outcome
	func() {
		defer func() {
			if v := recover(); v != nil {
				s.opts.Logger.Error("investigation panicked", "investigation", id, "panic", v)
				outcome = Outcome{Status: StatusFailed, Error: "The investigation failed unexpectedly."}
			}
		}()
		ctx, cancel := context.WithTimeout(s.ctx, s.opts.Timeout)
		defer cancel()
		outcome = s.opts.Engine.RunTurn(ctx, in, s.opts.Store)
	}()
	fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.opts.Store.Finish(fctx, id, in.TurnID, outcome, s.opts.Now()); err != nil {
		s.opts.Logger.Error("finish investigation", "investigation", id, "err", err)
	}
	s.opts.Logger.Info("investigation turn finished", "investigation", id, "turn", in.TurnID, "status", outcome.Status,
		"model_calls", outcome.Meta.ModelCalls, "stop_reason", outcome.Meta.StopReason)
}

// Shutdown cancels running investigations (they finish as failed) and waits
// for them to be recorded, or until ctx ends.
func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Get returns an investigation owned by userID.
func (s *Service) Get(ctx context.Context, userID, id int64) (Investigation, error) {
	return s.opts.Store.Get(ctx, userID, id)
}

// ToolCalls returns the trace of an investigation owned by userID.
func (s *Service) ToolCalls(ctx context.Context, userID, id int64) ([]ToolCall, error) {
	return s.opts.Store.ToolCalls(ctx, userID, id)
}

// Turns returns the questions and answers of an investigation owned by
// userID, in order.
func (s *Service) Turns(ctx context.Context, userID, id int64) ([]Turn, error) {
	return s.opts.Store.Turns(ctx, userID, id)
}

// List returns the user's investigations, newest first.
func (s *Service) List(ctx context.Context, userID int64, opts ListOptions) ([]Investigation, error) {
	return s.opts.Store.List(ctx, userID, opts)
}
