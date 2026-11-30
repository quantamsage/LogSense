package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testKey = "sk-ant-test-SECRET-key-0001"

// apiStub is a scripted Messages API endpoint.
type apiStub struct {
	mu       sync.Mutex
	replies  []stubReply
	requests []recordedRequest
}

type stubReply struct {
	status  int
	headers map[string]string
	body    string
	delay   time.Duration
}

type recordedRequest struct {
	header http.Header
	body   []byte
}

func (s *apiStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.requests = append(s.requests, recordedRequest{header: r.Header.Clone(), body: body})
	var rep stubReply
	if len(s.replies) > 0 {
		rep = s.replies[0]
		s.replies = s.replies[1:]
	} else {
		rep = stubReply{status: 500, body: `{"type":"error","error":{"type":"api_error","message":"no scripted reply"}}`}
	}
	s.mu.Unlock()
	if rep.delay > 0 {
		select {
		case <-time.After(rep.delay):
		case <-r.Context().Done():
			return
		}
	}
	for k, v := range rep.headers {
		w.Header().Set(k, v)
	}
	w.WriteHeader(rep.status)
	io.WriteString(w, rep.body)
}

func newStub(t *testing.T, replies ...stubReply) (*apiStub, *Anthropic) {
	t.Helper()
	stub := &apiStub{replies: replies}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	a, err := NewAnthropic(AnthropicConfig{
		APIKey: testKey, Model: "claude-opus-5-5", MaxTokens: 4096, Effort: "high",
		BaseURL: srv.URL, sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return stub, a
}

func ok(body string) stubReply { return stubReply{status: 200, body: body} }

const textReply = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
	"content":[{"type":"thinking","thinking":"","signature":"sig-abc"},{"type":"text","text":"All good."}],
	"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`

const toolReply = `{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5",
	"content":[{"type":"text","text":"Looking."},
	{"type":"tool_use","id":"toolu_1","name":"search_logs","input":{"query":"timeout","limit":5}},
	{"type":"tool_use","id":"toolu_2","name":"get_log_details","input":{"log_id":7}}],
	"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`

var testTools = []ToolDef{{Name: "search_logs", Description: "Search.", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}}

func TestAnthropicRequestShape(t *testing.T) {
	stub, a := newStub(t, ok(toolReply), ok(textReply))
	ctx := context.Background()
	req := Request{System: "be careful", Tools: testTools,
		Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("why errors?")}}}}
	resp, err := a.Send(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	uses := resp.ToolUses()
	if resp.StopReason != StopToolUse || len(uses) != 2 || uses[0].Name != "search_logs" ||
		string(uses[0].Input) != `{"query":"timeout","limit":5}` || resp.Text() != "Looking." {
		t.Fatalf("parsed %+v", resp)
	}

	// Replay: the assistant turn goes back verbatim, then the tool results.
	req.Messages = append(req.Messages, Message{Role: RoleAssistant, Blocks: resp.Blocks},
		Message{Role: RoleUser, Blocks: []Block{ToolResultBlock("toolu_1", "{}", false), ToolResultBlock("toolu_2", "not found", true)}})
	req.DisableTools = true
	resp, err = a.Send(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text() != "All good." || resp.StopReason != StopEndTurn || len(resp.Blocks) != 2 || resp.Blocks[0].Type != BlockOpaque {
		t.Fatalf("parsed %+v", resp)
	}

	first, second := stub.requests[0], stub.requests[1]
	h := first.header
	if h.Get("x-api-key") != testKey || h.Get("anthropic-version") != "2026-10-21" ||
		h.Get("anthropic-beta") != "server-side-fallback-2026-07-01" || h.Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v", h)
	}
	var body map[string]any
	if err := json.Unmarshal(first.body, &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "claude-opus-5-5" || body["max_tokens"] != float64(4096) || body["system"] != "be careful" ||
		body["fallbacks"] != "default" || body["tool_choice"].(map[string]any)["type"] != "auto" ||
		body["output_config"].(map[string]any)["effort"] != "high" {
		t.Fatalf("body %s", first.body)
	}
	if _, has := body["thinking"]; has {
		t.Error("thinking must be left to the model default")
	}
	for _, forbidden := range []string{"temperature", "top_p", "top_k"} {
		if _, has := body[forbidden]; has {
			t.Errorf("%s sent; API version 2026-10-21 rejects it", forbidden)
		}
	}
	var b2 struct {
		ToolChoice struct{ Type string } `json:"tool_choice"`
		Messages   []struct {
			Role    string
			Content []json.RawMessage
		}
	}
	if err := json.Unmarshal(second.body, &b2); err != nil {
		t.Fatal(err)
	}
	if b2.ToolChoice.Type != "none" || len(b2.Messages) != 3 {
		t.Fatalf("second request %s", second.body)
	}
	assistant := b2.Messages[1].Content
	if len(assistant) != 3 || !strings.Contains(string(assistant[1]), `"id":"toolu_1"`) {
		t.Fatalf("assistant replay %s", assistant)
	}
	results := string(b2.Messages[2].Content[0]) + string(b2.Messages[2].Content[1])
	if !strings.Contains(results, `"tool_use_id":"toolu_1"`) || !strings.Contains(results, `"is_error":true`) {
		t.Fatalf("tool results %s", results)
	}
	for _, r := range stub.requests {
		if strings.Contains(string(r.body), testKey) {
			t.Fatal("API key in request body")
		}
	}
}

func TestAnthropicNoFallbacksForOlderModels(t *testing.T) {
	stub, a := newStub(t, ok(textReply))
	a.cfg.Model = "claude-haiku-4-5"
	a.cfg.Effort = ""
	if _, err := a.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("hi")}}}}); err != nil {
		t.Fatal(err)
	}
	r := stub.requests[0]
	if r.header.Get("anthropic-beta") != "" || strings.Contains(string(r.body), "fallbacks") ||
		strings.Contains(string(r.body), "output_config") || strings.Contains(string(r.body), "tool_choice") {
		t.Fatalf("unexpected fields: %s %v", r.body, r.header)
	}
}

func errBody(typ, msg string) string {
	return `{"type":"error","error":{"type":"` + typ + `","message":"` + msg + `"}}`
}

func TestAnthropicErrors(t *testing.T) {
	cases := []struct {
		name    string
		replies []stubReply
		kind    ErrorKind
		calls   int
	}{
		{"auth", []stubReply{{status: 401, body: errBody("authentication_error", "invalid x-api-key")}}, KindAuth, 1},
		{"bad request", []stubReply{{status: 400, body: errBody("invalid_request_error", "messages: bad")}}, KindBadRequest, 1},
		{"rate limit retried then ok", []stubReply{{status: 429, headers: map[string]string{"retry-after": "1"}, body: errBody("rate_limit_error", "slow down")}, ok(textReply)}, "", 2},
		{"rate limit exhausted", []stubReply{
			{status: 429, body: errBody("rate_limit_error", "slow down")},
			{status: 429, body: errBody("rate_limit_error", "slow down")},
			{status: 429, body: errBody("rate_limit_error", "slow down")}}, KindRateLimit, 3},
		{"no retry hint", []stubReply{{status: 429, headers: map[string]string{"x-should-retry": "false"}, body: errBody("rate_limit_error", "spend limit")}}, KindRateLimit, 1},
		{"overloaded", []stubReply{{status: 529, body: errBody("overloaded_error", "busy")}, {status: 529}, {status: 529}}, KindOverloaded, 3},
		{"server", []stubReply{{status: 500, body: "<html>oops</html>"}, {status: 502}, {status: 500}}, KindServer, 3},
		{"not json", []stubReply{ok("{nope")}, KindMalformed, 1},
		{"not a message", []stubReply{ok(`{"type":"error","content":[]}`)}, KindMalformed, 1},
		{"no stop reason", []stubReply{ok(`{"type":"message","role":"assistant","content":[]}`)}, KindMalformed, 1},
		{"tool use without id", []stubReply{ok(`{"type":"message","role":"assistant","content":[{"type":"tool_use","name":"x","input":{}}],"stop_reason":"tool_use"}`)}, KindMalformed, 1},
		{"duplicate tool id", []stubReply{ok(`{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"a","name":"x","input":{}},{"type":"tool_use","id":"a","name":"y","input":{}}],"stop_reason":"tool_use"}`)}, KindMalformed, 1},
		{"tool stop without tools", []stubReply{ok(`{"type":"message","role":"assistant","content":[{"type":"text","text":"hm"}],"stop_reason":"tool_use"}`)}, KindMalformed, 1},
		{"refusal", []stubReply{ok(`{"type":"message","role":"assistant","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"x"}}`)}, KindRefused, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub, a := newStub(t, tc.replies...)
			_, err := a.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("q")}}}})
			if KindOf(err) != tc.kind {
				t.Fatalf("kind %q (%v), want %q", KindOf(err), err, tc.kind)
			}
			if len(stub.requests) != tc.calls {
				t.Fatalf("%d calls, want %d", len(stub.requests), tc.calls)
			}
			if err != nil && strings.Contains(err.Error(), testKey) {
				t.Fatal("key in error")
			}
		})
	}
}

func TestAnthropicMaxTokensStop(t *testing.T) {
	_, a := newStub(t, ok(`{"type":"message","role":"assistant","content":[{"type":"text","text":"partial"}],"stop_reason":"max_tokens"}`))
	resp, err := a.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("q")}}}})
	if err != nil || resp.StopReason != StopMaxTokens || resp.Text() != "partial" {
		t.Fatalf("%+v %v", resp, err)
	}
}

func TestAnthropicTimeoutAndCancel(t *testing.T) {
	_, a := newStub(t, stubReply{status: 200, body: textReply, delay: 2 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := a.Send(ctx, Request{Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("q")}}}})
	if KindOf(err) != KindTimeout || time.Since(start) > time.Second {
		t.Fatalf("timeout: %v after %s", err, time.Since(start))
	}

	_, a = newStub(t, stubReply{status: 200, body: textReply, delay: 2 * time.Second})
	ctx, cancel = context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	if _, err := a.Send(ctx, Request{Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("q")}}}}); KindOf(err) != KindCanceled {
		t.Fatalf("cancel: %v", err)
	}
}

func TestAnthropicDoesNotRetryPastDeadline(t *testing.T) {
	stub, a := newStub(t, stubReply{status: 429, headers: map[string]string{"retry-after": "20"}, body: errBody("rate_limit_error", "x")}, ok(textReply))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := a.Send(ctx, Request{Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("q")}}}})
	if KindOf(err) != KindRateLimit || len(stub.requests) != 1 {
		t.Fatalf("%v after %d calls", err, len(stub.requests))
	}
}

func TestAnthropicRedactsEchoedKey(t *testing.T) {
	_, a := newStub(t, stubReply{status: 400, body: errBody("invalid_request_error", "bad key "+testKey)})
	_, err := a.Send(context.Background(), Request{Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("q")}}}})
	if err == nil || strings.Contains(err.Error(), testKey) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error %v", err)
	}
}

func TestNewAnthropicRequiresKey(t *testing.T) {
	if _, err := NewAnthropic(AnthropicConfig{Model: "m", MaxTokens: 10}); KindOf(err) != KindUnavailable {
		t.Fatalf("%v", err)
	}
}

func TestAnthropicStructuredOutput(t *testing.T) {
	stub, a := newStub(t, ok(`{"id":"msg_3","type":"message","role":"assistant","model":"claude-opus-5-5",
		"content":[{"type":"text","text":"{\"title\":\"x\"}"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	schema := json.RawMessage(`{"type":"object","additionalProperties":false,"required":["title"],"properties":{"title":{"type":"string"}}}`)
	resp, err := a.Send(context.Background(), Request{System: "s", OutputSchema: schema,
		Messages: []Message{{Role: RoleUser, Blocks: []Block{TextBlock("report")}}}})
	if err != nil || resp.Text() != `{"title":"x"}` {
		t.Fatalf("%q %v", resp.Text(), err)
	}
	var body struct {
		OutputConfig struct {
			Effort string
			Format struct {
				Type   string
				Schema json.RawMessage
			}
		} `json:"output_config"`
		Tools []any `json:"tools"`
	}
	if err := json.Unmarshal(stub.requests[0].body, &body); err != nil {
		t.Fatal(err)
	}
	if body.OutputConfig.Effort != "high" || body.OutputConfig.Format.Type != "json_schema" ||
		!strings.Contains(string(body.OutputConfig.Format.Schema), `"required":["title"]`) || body.Tools != nil {
		t.Fatalf("body %s", stub.requests[0].body)
	}
}
