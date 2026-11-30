// Package ai is the provider-neutral interface to a large language model with
// tool use, plus its Anthropic implementation. It knows nothing about HTTP
// handlers, SQL or the LogSense tools: callers pass tool definitions in and get
// text and tool-use requests back.
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Role is the author of a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockType identifies the kind of a content block.
type BlockType string

const (
	BlockText       BlockType = "text"
	BlockToolUse    BlockType = "tool_use"
	BlockToolResult BlockType = "tool_result"
	// BlockOpaque is a provider-specific block (for example a thinking block)
	// that callers must not interpret but must send back unchanged.
	BlockOpaque BlockType = "opaque"
)

// Block is one piece of message content.
type Block struct {
	Type BlockType

	// Text is set for BlockText.
	Text string

	// ID, Name and Input are set for BlockToolUse. Input is the raw JSON the
	// model produced; it is not guaranteed to be valid or to match the schema.
	ID    string
	Name  string
	Input json.RawMessage

	// ToolUseID, Content and IsError are set for BlockToolResult.
	ToolUseID string
	Content   string
	IsError   bool

	// Raw is the block exactly as the provider returned it. Providers send it
	// back verbatim when the block is replayed, which some features (such as
	// thinking blocks) require. Callers never need to set it.
	Raw json.RawMessage
}

// TextBlock returns a text block.
func TextBlock(s string) Block { return Block{Type: BlockText, Text: s} }

// ToolResultBlock returns a tool_result block answering the tool use id.
func ToolResultBlock(id, content string, isError bool) Block {
	return Block{Type: BlockToolResult, ToolUseID: id, Content: content, IsError: isError}
}

// Message is one turn of the conversation.
type Message struct {
	Role   Role
	Blocks []Block
}

// ToolDef describes a tool the model may call.
type ToolDef struct {
	Name        string
	Description string
	InputSchema json.RawMessage // JSON Schema of the input object
}

// Request is one model call.
type Request struct {
	System   string
	Messages []Message
	Tools    []ToolDef
	// DisableTools keeps the tool definitions in the request (the history may
	// reference them) but forbids the model from calling any.
	DisableTools bool
	// OutputSchema, when set, constrains the final text to JSON matching this
	// JSON Schema (structured output). Providers that cannot enforce it must
	// still return JSON; callers validate the result either way.
	OutputSchema json.RawMessage
}

// StopReason says why the model stopped.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopOther     StopReason = "other"
)

// Usage counts tokens for one call.
type Usage struct {
	InputTokens  int
	OutputTokens int
}

// Response is the model's reply.
type Response struct {
	Blocks     []Block
	StopReason StopReason
	Model      string // the model that produced the reply
	Usage      Usage
}

// Text joins the response's text blocks.
func (r Response) Text() string {
	var out string
	for _, b := range r.Blocks {
		if b.Type == BlockText {
			if out != "" && b.Text != "" {
				out += "\n"
			}
			out += b.Text
		}
	}
	return out
}

// ToolUses returns the tool-use blocks in order.
func (r Response) ToolUses() []Block {
	var out []Block
	for _, b := range r.Blocks {
		if b.Type == BlockToolUse {
			out = append(out, b)
		}
	}
	return out
}

// Provider sends a conversation to a model.
type Provider interface {
	// Name identifies the provider for display ("anthropic", "demo").
	Name() string
	// Model is the configured model ID.
	Model() string
	// Send performs one model call. Errors are *Error values.
	Send(ctx context.Context, req Request) (Response, error)
}

// ErrorKind classifies provider failures.
type ErrorKind string

const (
	KindAuth        ErrorKind = "auth"        // bad or missing credentials, no permission
	KindRateLimit   ErrorKind = "rate_limit"  // 429 after retries
	KindOverloaded  ErrorKind = "overloaded"  // 529 / 503 after retries
	KindServer      ErrorKind = "server"      // other 5xx after retries
	KindBadRequest  ErrorKind = "bad_request" // 400, 404, 413, ...: the request itself was rejected
	KindTimeout     ErrorKind = "timeout"     // deadline exceeded
	KindCanceled    ErrorKind = "canceled"    // caller cancelled
	KindNetwork     ErrorKind = "network"     // connection failures after retries
	KindMalformed   ErrorKind = "malformed"   // the response could not be understood
	KindRefused     ErrorKind = "refused"     // the model declined to answer
	KindUnavailable ErrorKind = "unavailable" // the provider is not configured
)

// Error is a provider failure. Message is safe to store and show: it never
// contains credentials or the request body.
type Error struct {
	Kind       ErrorKind
	StatusCode int    // HTTP status, when there was one
	Type       string // provider error type, e.g. "rate_limit_error"
	Message    string
	RetryAfter time.Duration

	noRetry, forceRetry bool // set from the provider's retry hint
}

func (e *Error) Error() string {
	msg := string(e.Kind)
	if e.StatusCode != 0 {
		msg += fmt.Sprintf(" (HTTP %d)", e.StatusCode)
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// Retryable reports whether trying the same request again later may succeed.
func (e *Error) Retryable() bool {
	if e.noRetry {
		return false
	}
	if e.forceRetry {
		return true
	}
	switch e.Kind {
	case KindRateLimit, KindOverloaded, KindServer, KindNetwork:
		return true
	}
	return false
}

// KindOf returns the kind of err, or "" if it is not an *Error.
func KindOf(err error) ErrorKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}
