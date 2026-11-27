package ingest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Field aliases, in priority order. Keys are matched case-insensitively and
// may be dotted paths into nested objects ("log.level", "service.name").
var (
	timestampKeys = []string{"@timestamp", "timestamp", "time", "ts", "datetime", "date", "eventtime"}
	levelKeys     = []string{"level", "severity", "lvl", "loglevel", "log_level", "levelname", "log.level", "severity_text"}
	messageKeys   = []string{"message", "msg", "@message", "event", "log", "text"}
	serviceKeys   = []string{"service", "service.name", "service_name", "app", "application", "app_name", "name"}
	componentKeys = []string{"component", "logger", "logger_name", "module", "category", "log.logger"}
	sourceKeys    = []string{"source", "host", "hostname", "host.name", "file", "caller", "origin"}
)

// errNotObject is returned for JSON values other than objects.
var errNotObject = errors.New("expected a JSON object")

// ParseJSONRecord parses one JSON log record (an NDJSON line or a JSON array
// element). It returns an error when the text is not a JSON object.
func ParseJSONRecord(raw []byte, lineNumber int) (Entry, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return Entry{}, fmt.Errorf("invalid JSON: %s", describeJSONError(err))
	}
	if dec.More() {
		return Entry{}, errors.New("invalid JSON: unexpected data after the object")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return Entry{}, errNotObject
	}
	return entryFromObject(obj, string(raw), lineNumber), nil
}

func entryFromObject(obj map[string]any, raw string, lineNumber int) Entry {
	e := Entry{LineNumber: lineNumber, Raw: raw, Structured: true}

	if v, ok := lookup(obj, timestampKeys); ok {
		switch t := v.(type) {
		case string:
			e.Timestamp, _ = ParseTimestamp(t)
		case json.Number:
			if f, err := t.Float64(); err == nil {
				e.Timestamp, _ = EpochTimestamp(f)
			}
		}
	}
	if v, ok := lookup(obj, levelKeys); ok {
		switch l := v.(type) {
		case string:
			e.Level = NormalizeLevel(l)
		case json.Number:
			if f, err := l.Float64(); err == nil {
				e.Level = NormalizeNumericLevel(f)
			}
		}
	}
	if v, ok := lookupString(obj, messageKeys); ok {
		e.Message = v
	}
	e.Service, _ = lookupString(obj, serviceKeys)
	e.Component, _ = lookupString(obj, componentKeys)
	e.Source, _ = lookupString(obj, sourceKeys)

	if e.Message == "" {
		// No message field: keep the whole record searchable.
		e.Message = compactJSON(raw)
	}
	e.finish()
	return e
}

// lookup returns the first alias present with a non-null value.
func lookup(obj map[string]any, keys []string) (any, bool) {
	for _, key := range keys {
		if v, ok := lookupPath(obj, key); ok && v != nil {
			return v, true
		}
	}
	return nil, false
}

// lookupString is lookup for text fields. Objects and arrays are skipped (so an
// ECS "log": {...} object is not mistaken for a message); numbers and booleans
// are converted to text.
func lookupString(obj map[string]any, keys []string) (string, bool) {
	for _, key := range keys {
		v, ok := lookupPath(obj, key)
		if !ok || v == nil {
			continue
		}
		switch x := v.(type) {
		case string:
			if strings.TrimSpace(x) != "" {
				return x, true
			}
		case json.Number:
			return x.String(), true
		case bool:
			return fmt.Sprint(x), true
		}
	}
	return "", false
}

func lookupPath(obj map[string]any, path string) (any, bool) {
	if v, ok := getFold(obj, path); ok {
		return v, true
	}
	head, rest, nested := strings.Cut(path, ".")
	if !nested {
		return nil, false
	}
	child, ok := getFold(obj, head)
	if !ok {
		return nil, false
	}
	childObj, ok := child.(map[string]any)
	if !ok {
		return nil, false
	}
	return lookupPath(childObj, rest)
}

// getFold looks a key up case-insensitively, preferring an exact match.
func getFold(obj map[string]any, key string) (any, bool) {
	if v, ok := obj[key]; ok {
		return v, true
	}
	for k, v := range obj {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

func compactJSON(raw string) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(raw)); err != nil {
		return raw
	}
	return buf.String()
}

func describeJSONError(err error) string {
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return fmt.Sprintf("%s (at byte %d)", syntax.Error(), syntax.Offset)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return "unexpected end of record"
	}
	return err.Error()
}
