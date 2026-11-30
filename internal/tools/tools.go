// Package tools implements the investigation tools the AI may call. Each tool
// validates its arguments strictly, runs only parameterized, user-scoped
// queries through logstore, and returns size-limited JSON. The user ID is
// always supplied by the caller from the authenticated investigation, never
// taken from tool arguments, and there is no way to run arbitrary SQL.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"logsense/internal/logstore"
)

// Limits on tool input and output.
const (
	// MaxArgumentBytes caps the raw JSON arguments of one call.
	MaxArgumentBytes = 8 << 10
	// MaxResultBytes caps the JSON result of one call. Lists are shortened to
	// fit and the result is marked "truncated".
	MaxResultBytes = 24 << 10
	// DefaultLimit and MaxLimit bound the entries returned by list tools.
	DefaultLimit = 20
	MaxLimit     = 50
	// Message and raw-line lengths (characters) in results.
	listMessageChars   = 300
	detailMessageChars = 4000
	detailRawChars     = 8000
	// MaxContextMinutes bounds before_minutes / after_minutes.
	MaxContextMinutes = 240
	// MaxBuckets bounds the series returned by get_error_frequency.
	MaxBuckets = 180
	// maxServiceHints caps the known-services hint on empty results.
	maxServiceHints = 30
	// toolTimeout bounds one tool execution.
	toolTimeout = 15 * time.Second
)

// LogStore is the subset of *logstore.Store the tools use. Every method takes
// the user ID and scopes its query to it.
type LogStore interface {
	SearchLogs(ctx context.Context, userID int64, f logstore.Filter, req logstore.PageRequest) (logstore.Page, error)
	CountLogs(ctx context.Context, userID int64, f logstore.Filter) (int64, error)
	GetLog(ctx context.Context, userID, logID int64) (logstore.LogEntry, error)
	EntriesByID(ctx context.Context, userID int64, ids []int64) (map[int64]logstore.LogRow, error)
	Surrounding(ctx context.Context, userID int64, e logstore.LogEntry, sameService bool, n int) (before, after []logstore.LogRow, err error)
	ErrorSeries(ctx context.Context, userID int64, f logstore.Filter, iv logstore.Interval, from, to time.Time) ([]logstore.Bucket, error)
	CountByLevel(ctx context.Context, userID int64, f logstore.Filter) (logstore.LevelCounts, error)
	DataSpan(ctx context.Context, userID int64) (first, last time.Time, ok bool, err error)
	Services(ctx context.Context, userID int64) ([]string, error)
	TopErrorServices(ctx context.Context, userID int64, f logstore.Filter, limit int) ([]logstore.ServiceErrors, error)
	TopErrorMessages(ctx context.Context, userID int64, f logstore.Filter, limit int) ([]logstore.MessageGroup, error)
}

// Definition describes a tool to the model.
type Definition struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// Error codes returned to the model.
const (
	CodeInvalidArguments = "invalid_arguments"
	CodeNotFound         = "not_found"
	CodeUnknownTool      = "unknown_tool"
	CodeTimeout          = "timeout"
	CodeInternal         = "internal_error"
)

// Error is a tool failure that is safe to show to the model and the user. It
// never contains SQL, driver errors or data from other users.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func invalid(format string, args ...any) *Error {
	return &Error{Code: CodeInvalidArguments, Message: fmt.Sprintf(format, args...)}
}

// ------------------------------------------------------------------ arguments

// decodeArgs strictly decodes a JSON object into dst: unknown fields, wrong
// types, trailing data and non-objects are rejected with messages the model
// can act on.
func decodeArgs(raw json.RawMessage, dst any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	if len(raw) > MaxArgumentBytes {
		return invalid("arguments must be at most %d bytes", MaxArgumentBytes)
	}
	if !json.Valid(raw) {
		return invalid("arguments are not valid JSON")
	}
	if raw[0] != '{' {
		return invalid("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.As(err, &typeErr):
			field := typeErr.Field
			if field == "" {
				field = "arguments"
			}
			return invalid("argument %q must be %s", field, typeName(typeErr.Type.String()))
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			field := strings.TrimPrefix(err.Error(), "json: unknown field ")
			return invalid("unknown argument %s; this tool accepts only the parameters in its schema", truncate(field, 80))
		default:
			return invalid("arguments could not be read")
		}
	}
	return nil
}

func typeName(goType string) string {
	switch strings.TrimPrefix(goType, "*") {
	case "int", "int64":
		return "an integer"
	case "string":
		return "a string"
	case "float64":
		return "a number"
	case "bool":
		return "a boolean"
	}
	return "of the type given in the schema"
}

// parseTime parses an optional time argument.
func parseTime(name, s string) (time.Time, error) {
	t, err := logstore.ParseTimeInput(s)
	if err != nil {
		return time.Time{}, invalid("%s: %q is not a valid time; use ISO 8601 such as 2026-11-20T09:15:00Z (UTC when no zone is given)", name, truncate(s, 40))
	}
	return t, nil
}

func requiredTime(name, s string) (time.Time, error) {
	if strings.TrimSpace(s) == "" {
		return time.Time{}, invalid("%s is required", name)
	}
	return parseTime(name, s)
}

// timeRange parses optional start/end arguments.
func timeRange(startArg, endArg, start, end string) (time.Time, time.Time, error) {
	from, err := parseTime(startArg, start)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	to, err := parseTime(endArg, end)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if !from.IsZero() && !to.IsZero() && !from.Before(to) {
		return time.Time{}, time.Time{}, invalid("%s must be before %s", startArg, endArg)
	}
	return from, to, nil
}

// level validates an optional severity argument.
func level(s string) (string, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		return "", nil
	}
	for _, l := range logstore.Levels {
		if l == s {
			return s, nil
		}
	}
	return "", invalid("level must be one of %s", strings.Join(logstore.Levels, ", "))
}

// limit validates an optional result limit.
func limit(p *int, def, max int) (int, error) {
	if p == nil {
		return def, nil
	}
	if *p < 1 || *p > max {
		return 0, invalid("limit must be between 1 and %d", max)
	}
	return *p, nil
}

func nameArg(argName, s string, required bool) (string, error) {
	s = strings.TrimSpace(s)
	if required && s == "" {
		return "", invalid("%s is required", argName)
	}
	if utf8.RuneCountInString(s) > 200 {
		return "", invalid("%s must be at most 200 characters", argName)
	}
	if strings.ContainsRune(s, 0) {
		return "", invalid("%s contains an invalid character", argName)
	}
	return s, nil
}

// ------------------------------------------------------------------ result shapes

// entry is a log entry in list results.
type entry struct {
	ID               int64  `json:"id"`
	Timestamp        string `json:"timestamp,omitempty"`
	Level            string `json:"level,omitempty"`
	Service          string `json:"service,omitempty"`
	Component        string `json:"component,omitempty"`
	Message          string `json:"message"`
	MessageTruncated bool   `json:"message_truncated,omitempty"`
}

func toEntry(r logstore.LogRow) entry {
	msg, cut := clip(r.Message, listMessageChars)
	return entry{
		ID: r.ID, Timestamp: formatTime(r.Timestamp), Level: r.Level,
		Service: clipName(r.Service), Component: clipName(r.Component),
		Message: msg, MessageTruncated: cut,
	}
}

func toEntries(rows []logstore.LogRow) ([]entry, []int64) {
	out := make([]entry, 0, len(rows))
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		out = append(out, toEntry(r))
		ids = append(ids, r.ID)
	}
	return out, ids
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// clip shortens s to n characters, reporting whether it did.
func clip(s string, n int) (string, bool) {
	if utf8.RuneCountInString(s) <= n {
		return s, false
	}
	return string([]rune(s)[:n]) + "…", true
}

func clipName(s string) string {
	out, _ := clip(s, 100)
	return out
}

func truncate(s string, n int) string {
	out, _ := clip(s, n)
	return out
}
