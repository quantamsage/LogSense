package investigation

import (
	"encoding/json"
	"strings"
)

// EvidenceEntry is one log entry a tool returned to the model.
type EvidenceEntry struct {
	ID        int64  `json:"id"`
	Timestamp string `json:"timestamp,omitempty"`
	Level     string `json:"level,omitempty"`
	Service   string `json:"service,omitempty"`
	Message   string `json:"message"`
	// Role says where the entry appeared: "match", "anchor", "before",
	// "after", "detail" or "example" (a pattern's latest occurrence).
	Role string `json:"role"`
}

// maxEvidencePerCall bounds the entries shown per tool call.
const maxEvidencePerCall = 60

// ExtractEvidence returns the log entries in a recorded tool result, in the
// order the tool returned them. It reads only the stored result JSON, so it
// shows exactly what the model saw (or less, when a result was too large to
// store). Failed calls and results without entries return nil.
func ExtractEvidence(c ToolCall) []EvidenceEntry {
	if c.Result == "" || c.Error != "" {
		return nil
	}
	var r map[string]json.RawMessage
	if json.Unmarshal([]byte(c.Result), &r) != nil {
		return nil
	}
	var out []EvidenceEntry
	add := func(raw json.RawMessage, role string) {
		var e EvidenceEntry
		if json.Unmarshal(raw, &e) == nil && e.ID > 0 && len(out) < maxEvidencePerCall {
			e.Role = role
			out = append(out, e)
		}
	}
	list := func(key, role string) {
		var items []json.RawMessage
		if json.Unmarshal(r[key], &items) == nil {
			for _, it := range items {
				add(it, role)
			}
		}
	}
	switch {
	case r["anchor"] != nil: // get_related_events
		list("before", "before")
		add(r["anchor"], "anchor")
		list("after", "after")
	case r["entries"] != nil: // search_logs, get_service_logs, get_request_trace
		list("entries", "match")
	case r["patterns"] != nil: // get_top_error_patterns
		var pats []struct {
			Example json.RawMessage `json:"latest_example"`
		}
		if json.Unmarshal(r["patterns"], &pats) == nil {
			for _, p := range pats {
				if p.Example != nil {
					add(p.Example, "example")
				}
			}
		}
	case r["id"] != nil && r["raw_content"] != nil: // get_log_details
		add([]byte(c.Result), "detail")
	}
	for i := range out {
		out[i].Level = strings.ToUpper(out[i].Level)
	}
	return out
}
