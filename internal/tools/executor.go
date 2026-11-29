package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"logsense/internal/logstore"
)

// Result is the outcome of one tool call.
type Result struct {
	// Output is the JSON result (nil when Err is set).
	Output json.RawMessage
	Err    *Error
	// Summary is a one-line description for the investigation trace.
	Summary string
	// LogIDs lists the log entries that appear in Output, so cited IDs can be
	// checked against what the model actually saw.
	LogIDs []int64
	// Truncated is true when Output was shortened to fit the limits.
	Truncated bool
}

// ErrorJSON renders a failed result for the model.
func (r Result) ErrorJSON() json.RawMessage {
	b, _ := json.Marshal(map[string]*Error{"error": r.Err})
	return b
}

// Executor runs tools against a LogStore.
type Executor struct {
	store  LogStore
	logger *slog.Logger
	tools  map[string]tool
}

type tool struct {
	def Definition
	run func(ctx context.Context, userID int64, args json.RawMessage) (output, error)
}

// output is what a tool implementation returns before encoding.
type output struct {
	payload   any
	summary   string
	logIDs    []int64
	truncated bool
	// shrink, when set, returns a smaller payload holding at most keep list
	// items; it is used to fit MaxResultBytes.
	shrink func(keep int) (any, []int64)
	items  int
}

// New returns an Executor with the investigation tools.
func New(store LogStore, logger *slog.Logger) *Executor {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	e := &Executor{store: store, logger: logger, tools: map[string]tool{}}
	for _, t := range []tool{
		{definitions[SearchLogs], e.searchLogs},
		{definitions[GetLogDetails], e.getLogDetails},
		{definitions[GetErrorFrequency], e.getErrorFrequency},
		{definitions[GetServiceLogs], e.getServiceLogs},
		{definitions[CompareErrorPeriods], e.compareErrorPeriods},
		{definitions[GetRelatedEvents], e.getRelatedEvents},
		{definitions[GetTopErrorPatterns], e.getTopErrorPatterns},
		{definitions[GetRequestTrace], e.getRequestTrace},
	} {
		e.tools[t.def.Name] = t
	}
	return e
}

// Definitions returns the tool definitions in a stable order.
func (e *Executor) Definitions() []Definition {
	out := make([]Definition, 0, len(e.tools))
	for _, name := range toolOrder {
		out = append(out, e.tools[name].def)
	}
	return out
}

// Execute runs one tool call for userID. userID comes from the authenticated
// investigation; arguments can never change it. Execute never returns raw
// internal errors: failures are reported in Result.Err.
func (e *Executor) Execute(ctx context.Context, userID int64, name string, args json.RawMessage) (res Result) {
	t, ok := e.tools[name]
	if !ok {
		return Result{Err: &Error{Code: CodeUnknownTool, Message: fmt.Sprintf("there is no tool named %q; available tools: %s", truncate(name, 60), strings.Join(toolOrder, ", "))}, Summary: "unknown tool"}
	}
	if userID <= 0 {
		e.logger.Error("tool called without a user", "tool", name)
		return Result{Err: &Error{Code: CodeInternal, Message: "the tool could not run"}, Summary: "error"}
	}
	defer func() {
		if v := recover(); v != nil {
			e.logger.Error("tool panicked", "tool", name, "panic", v)
			res = Result{Err: &Error{Code: CodeInternal, Message: "the tool failed unexpectedly"}, Summary: "error"}
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()

	out, err := t.run(ctx, userID, args)
	if err != nil {
		te := e.publicError(ctx, name, err)
		return Result{Err: te, Summary: te.Code}
	}
	data, ids, truncated, err := encodeWithin(out, MaxResultBytes)
	if err != nil {
		e.logger.Error("encode tool result", "tool", name, "err", err)
		return Result{Err: &Error{Code: CodeInternal, Message: "the tool result could not be encoded"}, Summary: "error"}
	}
	summary := out.summary
	if truncated && !out.truncated {
		summary += " (shortened to fit the size limit)"
	}
	return Result{Output: data, Summary: summary, LogIDs: ids, Truncated: truncated || out.truncated}
}

// publicError maps any failure to a safe tool error.
func (e *Executor) publicError(ctx context.Context, name string, err error) *Error {
	var te *Error
	switch {
	case errors.As(err, &te):
		return te
	case errors.Is(err, logstore.ErrInvalidFilter):
		return &Error{Code: CodeInvalidArguments, Message: strings.TrimPrefix(err.Error(), logstore.ErrInvalidFilter.Error()+": ")}
	case errors.Is(err, logstore.ErrNotFound):
		return &Error{Code: CodeNotFound, Message: "no log entry with that id exists"}
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil:
		return &Error{Code: CodeTimeout, Message: "the query took too long; narrow the time range or filters"}
	default:
		// Internal details (SQL, driver messages) go to the server log only.
		e.logger.Error("tool failed", "tool", name, "err", err)
		return &Error{Code: CodeInternal, Message: "the log store could not complete this request"}
	}
}

// encodeWithin marshals out, shrinking its list until it fits maxBytes.
// encoding/json escapes <, > and & in strings, so log text can never close
// the markup the engine wraps around results.
func encodeWithin(out output, maxBytes int) ([]byte, []int64, bool, error) {
	data, err := json.Marshal(out.payload)
	if err != nil {
		return nil, nil, false, err
	}
	if len(data) <= maxBytes || out.shrink == nil {
		if len(data) > maxBytes {
			return nil, nil, false, fmt.Errorf("result of %d bytes exceeds the limit", len(data))
		}
		return data, out.logIDs, false, nil
	}
	keep := out.items
	for keep > 0 {
		next := keep * maxBytes / len(data)
		if next >= keep {
			next = keep - 1
		}
		keep = next
		payload, ids := out.shrink(keep)
		data, err = json.Marshal(payload)
		if err != nil {
			return nil, nil, false, err
		}
		if len(data) <= maxBytes {
			return data, ids, true, nil
		}
	}
	return nil, nil, false, fmt.Errorf("result does not fit %d bytes", maxBytes)
}
