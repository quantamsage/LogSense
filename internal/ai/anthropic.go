package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The Anthropic Messages API is called with net/http and encoding/json rather
// than the official Go SDK: LogSense uses one endpoint with a handful of
// fields, wraps it behind the Provider interface anyway, and keeps its
// dependency list short. See the README for the trade-off.

const (
	defaultAnthropicURL = "https://api.anthropic.com"
	anthropicVersion    = "2026-10-21"
	// fallbackBeta enables server-side refusal fallbacks ("fallbacks": "default").
	fallbackBeta = "server-side-fallback-2026-07-01"

	maxResponseBytes = 8 << 20
	maxErrorBytes    = 64 << 10
	maxRetryWait     = 30 * time.Second
)

// AnthropicConfig configures the Anthropic provider.
type AnthropicConfig struct {
	APIKey    string
	Model     string
	MaxTokens int
	Effort    string // output_config.effort; empty leaves the model default
	// BaseURL overrides https://api.anthropic.com (tests).
	BaseURL string
	// HTTPClient defaults to a client without its own timeout: every call is
	// bounded by the context the caller passes.
	HTTPClient *http.Client
	// MaxRetries for rate limits, overload, 5xx and network errors (default 2;
	// negative disables retries).
	MaxRetries int
	// sleep is replaced in tests.
	sleep func(context.Context, time.Duration) error
}

// Anthropic implements Provider with the Claude Messages API.
type Anthropic struct {
	cfg AnthropicConfig
}

// NewAnthropic returns an Anthropic provider. The API key stays inside the
// provider and is only ever written to the x-api-key request header.
func NewAnthropic(cfg AnthropicConfig) (*Anthropic, error) {
	if cfg.APIKey == "" {
		return nil, &Error{Kind: KindUnavailable, Message: "no API key configured"}
	}
	if cfg.Model == "" || cfg.MaxTokens <= 0 {
		return nil, errors.New("ai: model and max tokens are required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultAnthropicURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 2
	}
	if cfg.sleep == nil {
		cfg.sleep = sleepCtx
	}
	return &Anthropic{cfg: cfg}, nil
}

func (a *Anthropic) Name() string  { return "anthropic" }
func (a *Anthropic) Model() string { return a.cfg.Model }

// ------------------------------------------------------------------ wire types

type wireRequest struct {
	Model        string            `json:"model"`
	MaxTokens    int               `json:"max_tokens"`
	System       string            `json:"system,omitempty"`
	Messages     []wireMessage     `json:"messages"`
	Tools        []wireTool        `json:"tools,omitempty"`
	ToolChoice   *wireToolChoice   `json:"tool_choice,omitempty"`
	OutputConfig *wireOutputConfig `json:"output_config,omitempty"`
	Fallbacks    string            `json:"fallbacks,omitempty"`
}

type wireMessage struct {
	Role    Role              `json:"role"`
	Content []json.RawMessage `json:"content"`
}

type wireTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type wireToolChoice struct {
	Type string `json:"type"`
}

type wireOutputConfig struct {
	Effort string      `json:"effort,omitempty"`
	Format *wireFormat `json:"format,omitempty"`
}

// wireFormat requests structured output: the response text is JSON that
// follows Schema.
type wireFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

type wireResponse struct {
	Type        string            `json:"type"`
	Role        string            `json:"role"`
	Model       string            `json:"model"`
	Content     []json.RawMessage `json:"content"`
	StopReason  *string           `json:"stop_reason"`
	StopDetails *struct {
		Category    *string `json:"category"`
		Explanation string  `json:"explanation"`
	} `json:"stop_details"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

type wireBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type wireError struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// ------------------------------------------------------------------ request

// supportsDefaultFallbacks lists model families that accept "fallbacks":
// "default" (server-side retry of classifier refusals on another model).
func supportsDefaultFallbacks(model string) bool {
	for _, p := range []string{"claude-opus-5", "claude-fable-5", "claude-mythos-5", "claude-sonnet-5-5"} {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

func (a *Anthropic) buildRequest(req Request) ([]byte, error) {
	w := wireRequest{
		Model:     a.cfg.Model,
		MaxTokens: a.cfg.MaxTokens,
		System:    req.System,
	}
	if a.cfg.Effort != "" || len(req.OutputSchema) > 0 {
		w.OutputConfig = &wireOutputConfig{Effort: a.cfg.Effort}
	}
	if len(req.OutputSchema) > 0 {
		w.OutputConfig.Format = &wireFormat{Type: "json_schema", Schema: req.OutputSchema}
	}
	if supportsDefaultFallbacks(a.cfg.Model) {
		w.Fallbacks = "default"
	}
	for _, t := range req.Tools {
		w.Tools = append(w.Tools, wireTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	if len(w.Tools) > 0 {
		// Forced tool choice ("any"/"tool") is rejected by current models, so
		// the loop only ever chooses between "auto" and "none".
		choice := "auto"
		if req.DisableTools {
			choice = "none"
		}
		w.ToolChoice = &wireToolChoice{Type: choice}
	}
	for _, m := range req.Messages {
		wm := wireMessage{Role: m.Role}
		for _, b := range m.Blocks {
			raw, err := encodeBlock(b)
			if err != nil {
				return nil, err
			}
			if raw != nil {
				wm.Content = append(wm.Content, raw)
			}
		}
		if len(wm.Content) == 0 {
			return nil, fmt.Errorf("ai: empty %s message", m.Role)
		}
		w.Messages = append(w.Messages, wm)
	}
	return json.Marshal(w)
}

// encodeBlock renders a block for the API. Blocks that came from the API are
// replayed byte for byte.
func encodeBlock(b Block) (json.RawMessage, error) {
	if len(b.Raw) > 0 {
		return b.Raw, nil
	}
	switch b.Type {
	case BlockText:
		return json.Marshal(map[string]any{"type": "text", "text": b.Text})
	case BlockToolUse:
		input := b.Input
		if !json.Valid(input) {
			input = json.RawMessage(`{}`)
		}
		return json.Marshal(map[string]any{"type": "tool_use", "id": b.ID, "name": b.Name, "input": input})
	case BlockToolResult:
		m := map[string]any{"type": "tool_result", "tool_use_id": b.ToolUseID, "content": b.Content}
		if b.IsError {
			m["is_error"] = true
		}
		return json.Marshal(m)
	case BlockOpaque:
		return nil, nil // nothing to replay without the original bytes
	}
	return nil, fmt.Errorf("ai: unknown block type %q", b.Type)
}

// ------------------------------------------------------------------ send

// Send performs one Messages API call, retrying transient failures.
func (a *Anthropic) Send(ctx context.Context, req Request) (Response, error) {
	body, err := a.buildRequest(req)
	if err != nil {
		return Response{}, &Error{Kind: KindBadRequest, Message: err.Error()}
	}
	retries := a.cfg.MaxRetries
	if retries < 0 {
		retries = 0
	}
	for attempt := 0; ; attempt++ {
		resp, err := a.sendOnce(ctx, body)
		var e *Error
		if err == nil || !errors.As(err, &e) || !e.Retryable() || attempt >= retries {
			return resp, err
		}
		wait := e.RetryAfter
		if wait <= 0 {
			wait = time.Duration(1<<attempt) * time.Second
		}
		if wait > maxRetryWait {
			wait = maxRetryWait
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
			return Response{}, err // waiting would outlive the caller's deadline
		}
		if serr := a.cfg.sleep(ctx, wait); serr != nil {
			return Response{}, ctxError(ctx)
		}
	}
}

func (a *Anthropic) sendOnce(ctx context.Context, body []byte) (Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return Response{}, &Error{Kind: KindBadRequest, Message: "could not build the request"}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("x-api-key", a.cfg.APIKey)
	httpReq.Header.Set("anthropic-version", anthropicVersion)
	if supportsDefaultFallbacks(a.cfg.Model) {
		httpReq.Header.Set("anthropic-beta", fallbackBeta)
	}

	httpResp, err := a.cfg.HTTPClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, ctxError(ctx)
		}
		var netErr interface{ Timeout() bool }
		if errors.As(err, &netErr) && netErr.Timeout() {
			return Response{}, &Error{Kind: KindTimeout, Message: "the request to the model timed out"}
		}
		// The error text can include the URL but never headers; still keep it generic.
		return Response{}, &Error{Kind: KindNetwork, Message: "could not reach the model API"}
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		return Response{}, a.statusError(httpResp)
	}
	data, err := io.ReadAll(io.LimitReader(httpResp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, ctxError(ctx)
		}
		return Response{}, &Error{Kind: KindNetwork, Message: "the response was cut off"}
	}
	if len(data) > maxResponseBytes {
		return Response{}, &Error{Kind: KindMalformed, Message: "the response was too large"}
	}
	return parseResponse(data)
}

func ctxError(ctx context.Context) *Error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &Error{Kind: KindTimeout, Message: "the time limit was reached while waiting for the model"}
	}
	return &Error{Kind: KindCanceled, Message: "the request was cancelled"}
}

// statusError maps a non-200 response to an *Error.
func (a *Anthropic) statusError(resp *http.Response) *Error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	var we wireError
	_ = json.Unmarshal(data, &we)
	e := &Error{
		StatusCode: resp.StatusCode,
		Type:       we.Error.Type,
		Message:    a.safeMessage(we.Error.Message),
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		e.Kind = KindAuth
	case resp.StatusCode == http.StatusTooManyRequests:
		e.Kind = KindRateLimit
	case resp.StatusCode == 529 || resp.StatusCode == http.StatusServiceUnavailable:
		e.Kind = KindOverloaded
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusGatewayTimeout:
		e.Kind = KindTimeout
	case resp.StatusCode >= 500:
		e.Kind = KindServer
	default:
		e.Kind = KindBadRequest
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("retry-after"))); err == nil && secs >= 0 {
		e.RetryAfter = time.Duration(secs) * time.Second
	}
	// The API can say explicitly whether a retry is worthwhile (for example a
	// spend limit returns 429 that no retry can fix).
	switch resp.Header.Get("x-should-retry") {
	case "false":
		e.noRetry = true
	case "true":
		e.forceRetry = true
	}
	return e
}

// safeMessage shortens a provider message and removes the API key should it
// ever be echoed back.
func (a *Anthropic) safeMessage(s string) string {
	if a.cfg.APIKey != "" {
		s = strings.ReplaceAll(s, a.cfg.APIKey, "[redacted]")
	}
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 300 {
		s = string([]rune(s)[:300]) + "…"
	}
	return s
}

// parseResponse validates and converts a Messages API response.
func parseResponse(data []byte) (Response, error) {
	var w wireResponse
	if err := json.Unmarshal(data, &w); err != nil {
		return Response{}, &Error{Kind: KindMalformed, Message: "the response was not valid JSON"}
	}
	if w.Type != "message" || w.Role != "assistant" || w.Content == nil || w.StopReason == nil {
		return Response{}, &Error{Kind: KindMalformed, Message: "the response was not an assistant message"}
	}
	out := Response{Model: w.Model, Usage: Usage{InputTokens: w.Usage.InputTokens, OutputTokens: w.Usage.OutputTokens}}

	switch *w.StopReason {
	case "end_turn", "stop_sequence":
		out.StopReason = StopEndTurn
	case "tool_use":
		out.StopReason = StopToolUse
	case "max_tokens", "model_context_window_exceeded":
		out.StopReason = StopMaxTokens
	case "refusal":
		msg := "the model declined to continue this investigation"
		if w.StopDetails != nil {
			if w.StopDetails.Category != nil && *w.StopDetails.Category != "" {
				msg += " (category: " + *w.StopDetails.Category + ")"
			}
		}
		return Response{}, &Error{Kind: KindRefused, Message: msg}
	default:
		out.StopReason = StopOther
	}

	seen := map[string]bool{}
	for _, raw := range w.Content {
		var b wireBlock
		if err := json.Unmarshal(raw, &b); err != nil || b.Type == "" {
			return Response{}, &Error{Kind: KindMalformed, Message: "the response contained an invalid content block"}
		}
		switch b.Type {
		case "text":
			out.Blocks = append(out.Blocks, Block{Type: BlockText, Text: b.Text, Raw: raw})
		case "tool_use":
			if b.ID == "" || b.Name == "" || seen[b.ID] {
				return Response{}, &Error{Kind: KindMalformed, Message: "the response contained a tool call without a unique id or name"}
			}
			seen[b.ID] = true
			out.Blocks = append(out.Blocks, Block{Type: BlockToolUse, ID: b.ID, Name: b.Name, Input: b.Input, Raw: raw})
		default:
			// thinking, redacted_thinking, fallback and future block types:
			// kept verbatim so they can be sent back unchanged.
			out.Blocks = append(out.Blocks, Block{Type: BlockOpaque, Raw: raw})
		}
	}
	if out.StopReason == StopToolUse && len(out.ToolUses()) == 0 {
		return Response{}, &Error{Kind: KindMalformed, Message: "the model stopped for tool use without requesting a tool"}
	}
	return out, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
