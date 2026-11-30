package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"logsense/internal/ai"
	"logsense/internal/tools"
)

// Tools is what the engine needs from the tool layer. Every method takes the
// user ID from the investigation; nothing the model sends can change it.
type Tools interface {
	Definitions() []tools.Definition
	Execute(ctx context.Context, userID int64, name string, args json.RawMessage) tools.Result
	Overview(ctx context.Context, userID int64) (json.RawMessage, error)
	OwnedLogIDs(ctx context.Context, userID int64, ids []int64) (map[int64]bool, error)
	// KnownServices lists the user's service names (for claim checks).
	KnownServices(ctx context.Context, userID int64) ([]string, error)
}

// Recorder stores the trace of tool calls as they happen.
type Recorder interface {
	RecordToolCall(ctx context.Context, investigationID int64, c ToolCall) error
}

// EngineConfig bounds the loop.
type EngineConfig struct {
	// MaxToolCalls is the most tool executions per investigation.
	MaxToolCalls int
	Now          func() time.Time
	Logger       *slog.Logger
}

// Engine runs investigations. It is safe for concurrent use.
type Engine struct {
	provider ai.Provider
	tools    Tools
	cfg      EngineConfig
	defs     []ai.ToolDef
}

// NewEngine returns an Engine.
func NewEngine(provider ai.Provider, t Tools, cfg EngineConfig) *Engine {
	if cfg.MaxToolCalls < 1 {
		cfg.MaxToolCalls = 1
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	var defs []ai.ToolDef
	for _, d := range t.Definitions() {
		defs = append(defs, ai.ToolDef{Name: d.Name, Description: d.Description, InputSchema: d.InputSchema})
	}
	return &Engine{provider: provider, tools: t, cfg: cfg, defs: defs}
}

// ModelName identifies the provider and model for storage.
func (e *Engine) ModelName() string { return e.provider.Name() + "/" + e.provider.Model() }

// TurnInput describes one turn (question) of an investigation.
type TurnInput struct {
	UserID          int64
	InvestigationID int64
	// TurnID is stored with every tool call of the turn (0: not stored per turn).
	TurnID   int64
	Question string
	// FirstSeq is the sequence number of the turn's first tool call
	// (default 1); numbers run across the turns of an investigation.
	FirstSeq int
	// Prior holds the earlier turns of the investigation, oldest first. Only
	// a bounded summary of them reaches the model (see priorContext).
	Prior []PriorTurn
}

// PriorTurn is an earlier question of the investigation and its answer.
type PriorTurn struct {
	Number   int
	Question string
	Status   Status
	Answer   string
	// EvidenceIDs are the log IDs the answer cited that were verified, i.e.
	// returned by a tool earlier in this investigation.
	EvidenceIDs []int64
}

// run holds the state of one investigation turn.
type run struct {
	e         *Engine
	userID    int64
	invID     int64
	turnID    int64
	rec       Recorder
	messages  []ai.Message
	meta      ResultMeta
	seq       int            // tool calls requested, including refused ones
	executed  int            // tool calls counted against the limit
	retrieved map[int64]bool // log IDs returned by tools in this investigation
	// corpus is the lower-cased text the model was given (opening message
	// and tool results), used to check claims in the final answer.
	corpus strings.Builder
}

// Run investigates question for userID. It always returns an Outcome; the
// loop is bounded by MaxToolCalls and by ctx.
//
// Bounds: every model turn that requests tools either executes at least one
// counted call or hits the limit, and after the limit the model gets exactly
// one more turn with tools disabled. So there are at most MaxToolCalls + 2
// model calls.
func (e *Engine) Run(ctx context.Context, userID, investigationID int64, question string, rec Recorder) Outcome {
	return e.RunTurn(ctx, TurnInput{UserID: userID, InvestigationID: investigationID, Question: question}, rec)
}

// RunTurn investigates one question of an investigation. The tool-call limit
// applies to each turn separately.
func (e *Engine) RunTurn(ctx context.Context, in TurnInput, rec Recorder) Outcome {
	userID, investigationID := in.UserID, in.InvestigationID
	r := &run{e: e, userID: userID, invID: investigationID, turnID: in.TurnID, rec: rec, retrieved: map[int64]bool{}}
	if in.FirstSeq > 1 {
		r.seq = in.FirstSeq - 1
	}

	overview, err := e.tools.Overview(ctx, userID)
	if err != nil {
		e.cfg.Logger.Warn("investigation overview failed", "investigation", investigationID, "err", err)
		overview = nil
	}
	in.Prior = e.dropDeletedEvidence(ctx, userID, in.Prior)
	prior, evidence := priorContext(in.Prior)
	// Entries cited (and verified) in earlier turns were returned by tools in
	// this investigation, so citing them again counts as verified.
	for _, id := range evidence {
		r.retrieved[id] = true
	}
	opening := turnMessage(in.Question, overview, prior)
	r.addCorpus(opening)
	r.messages = []ai.Message{{Role: ai.RoleUser, Blocks: []ai.Block{ai.TextBlock(opening)}}}

	forced := false
	maxModelCalls := e.cfg.MaxToolCalls + 2
	for call := 0; call < maxModelCalls; call++ {
		resp, err := e.provider.Send(ctx, ai.Request{System: systemPrompt, Messages: r.messages, Tools: e.defs, DisableTools: forced})
		r.meta.ModelCalls++
		if err != nil {
			return r.failed(err)
		}
		r.meta.InputTokens += resp.Usage.InputTokens
		r.meta.OutputTokens += resp.Usage.OutputTokens
		r.messages = append(r.messages, ai.Message{Role: ai.RoleAssistant, Blocks: resp.Blocks})

		uses := resp.ToolUses()
		text := strings.TrimSpace(resp.Text())
		switch {
		case resp.StopReason == ai.StopMaxTokens:
			// A cut-off turn may hold half-written tool calls: never run them.
			r.meta.StopReason = "max_tokens"
			return r.finish(ctx, StatusIncomplete, text, "The model's response reached the output token limit (LOGSENSE_AI_MAX_TOKENS), so the analysis may be cut off.")
		case len(uses) == 0:
			if text == "" {
				r.meta.StopReason = "empty_answer"
				return r.finish(ctx, StatusIncomplete, "", "The model ended without writing an analysis.")
			}
			r.meta.StopReason = "final_answer"
			if forced {
				r.meta.StopReason = "tool_limit_forced_answer"
				r.meta.Warnings = append(r.meta.Warnings, fmt.Sprintf("The tool-call limit (%d) was reached; the model was asked to answer with the evidence gathered so far.", e.cfg.MaxToolCalls))
			}
			return r.finish(ctx, StatusCompleted, text, "")
		case forced:
			r.meta.StopReason = "tools_after_limit"
			return r.finish(ctx, StatusIncomplete, text, "The model kept requesting tools after the tool-call limit was reached.")
		}

		results, err := r.runTools(ctx, uses)
		if err != nil {
			return r.failed(err)
		}
		if r.executed >= e.cfg.MaxToolCalls {
			forced = true
			results = append(results, ai.TextBlock(limitNotice))
		}
		r.messages = append(r.messages, ai.Message{Role: ai.RoleUser, Blocks: results})
	}
	// Unreachable with the bounds above, kept as a hard stop.
	r.meta.StopReason = "model_call_limit"
	return r.finish(ctx, StatusIncomplete, "", "The investigation stopped after the maximum number of model calls.")
}

// dropDeletedEvidence removes evidence IDs of earlier turns that no longer
// exist (their upload was deleted), so they are neither offered to the model
// nor treated as verified when cited again. On a lookup error the list is
// kept: the citation check still looks every cited ID up.
func (e *Engine) dropDeletedEvidence(ctx context.Context, userID int64, prior []PriorTurn) []PriorTurn {
	var ids []int64
	for _, t := range prior {
		ids = append(ids, t.EvidenceIDs...)
	}
	if len(ids) == 0 {
		return prior
	}
	owned, err := e.tools.OwnedLogIDs(ctx, userID, ids)
	if err != nil {
		e.cfg.Logger.Warn("check earlier evidence", "err", err)
		return prior
	}
	out := make([]PriorTurn, len(prior))
	for i, t := range prior {
		kept := []int64{}
		for _, id := range t.EvidenceIDs {
			if owned[id] {
				kept = append(kept, id)
			}
		}
		t.EvidenceIDs = kept
		out[i] = t
	}
	return out
}

// runTools validates and executes the tool calls of one model turn and
// returns one tool_result block per call, in order.
func (r *run) runTools(ctx context.Context, uses []ai.Block) ([]ai.Block, error) {
	var results []ai.Block
	for _, u := range uses {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.seq++
		call := ToolCall{TurnID: r.turnID, Seq: r.seq, ToolName: u.Name, Arguments: storedArguments(u.Input), CreatedAt: r.e.cfg.Now()}
		if call.ToolName == "" {
			call.ToolName = "(unnamed)"
		}

		if r.executed >= r.e.cfg.MaxToolCalls {
			call.Error = "limit_reached: the tool-call limit was reached; this call was not executed"
			call.Summary = "not executed"
			if err := r.record(ctx, call); err != nil {
				return nil, err
			}
			results = append(results, ai.ToolResultBlock(u.ID, errorJSON("limit_reached", "The tool-call limit was reached; this call was not executed."), true))
			continue
		}

		start := time.Now()
		res := r.e.tools.Execute(ctx, r.userID, u.Name, u.Input)
		call.Duration = time.Since(start)
		call.Counted = true
		r.executed++
		call.Summary = res.Summary
		if res.Err != nil {
			call.Error = res.Err.Code + ": " + res.Err.Message
			results = append(results, ai.ToolResultBlock(u.ID, string(res.ErrorJSON()), true))
		} else {
			call.Result, call.ResultTruncated = storedResult(res.Output)
			call.ResultBytes = len(res.Output)
			call.ResultTruncated = call.ResultTruncated || res.Truncated
			for _, id := range res.LogIDs {
				r.retrieved[id] = true
			}
			r.addCorpus(string(res.Output))
			results = append(results, ai.ToolResultBlock(u.ID, wrapToolResult(u.Name, res.Output), false))
		}
		if err := r.record(ctx, call); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (r *run) record(ctx context.Context, c ToolCall) error {
	if r.rec == nil {
		return nil
	}
	// Use a context that survives the investigation deadline so the trace of
	// a call that just ran is not lost.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.rec.RecordToolCall(rctx, r.invID, c); err != nil {
		r.e.cfg.Logger.Error("record tool call", "investigation", r.invID, "err", err)
		return errRecord
	}
	return nil
}

var errRecord = errors.New("the tool call could not be recorded")

func errorJSON(code, msg string) string {
	b, _ := json.Marshal(map[string]map[string]string{"error": {"code": code, "message": msg}})
	return string(b)
}

// finish completes the investigation with the given status and text.
func (r *run) finish(ctx context.Context, status Status, text, problem string) Outcome {
	// Verification must not be skipped because the investigation deadline
	// passed while the model was answering.
	vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	r.checkAnalysis(vctx, text)
	return Outcome{Status: status, Result: text, Error: problem, Meta: r.meta}
}

// failed maps an error to a failed outcome with a message safe to show.
func (r *run) failed(err error) Outcome {
	r.meta.StopReason = "error"
	return Outcome{Status: StatusFailed, Error: describeError(err), Meta: r.meta}
}

// describeError turns provider and context errors into user-facing text.
func describeError(err error) string {
	if errors.Is(err, errRecord) {
		return "The investigation stopped because a tool call could not be recorded."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "The investigation reached its time limit (LOGSENSE_AI_TIMEOUT)."
	}
	if errors.Is(err, context.Canceled) {
		return "The investigation was cancelled (the server may be shutting down)."
	}
	var e *ai.Error
	if !errors.As(err, &e) {
		return "The investigation failed unexpectedly."
	}
	switch e.Kind {
	case ai.KindAuth:
		return "The AI provider rejected the credentials or permissions. Check LOGSENSE_ANTHROPIC_API_KEY. (" + e.Error() + ")"
	case ai.KindRateLimit:
		return "The AI provider's rate limit was reached. Wait a minute and try again."
	case ai.KindOverloaded:
		return "The AI provider is temporarily overloaded. Try again later."
	case ai.KindServer, ai.KindNetwork:
		return "The AI provider could not be reached or returned an error. Try again later. (" + e.Error() + ")"
	case ai.KindTimeout:
		return "The investigation reached its time limit while waiting for the model."
	case ai.KindCanceled:
		return "The investigation was cancelled (the server may be shutting down)."
	case ai.KindRefused:
		return "The model declined to continue this investigation: " + e.Message + "."
	case ai.KindMalformed:
		return "The AI provider returned a response LogSense could not understand: " + e.Message + "."
	case ai.KindBadRequest:
		return "The AI provider rejected the request: " + e.Message
	case ai.KindUnavailable:
		return "AI investigations are not configured."
	}
	return "The investigation failed: " + e.Error()
}
