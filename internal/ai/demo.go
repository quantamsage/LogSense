package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Demo is a development-only Provider that needs no API key and calls no
// LLM. It drives the real tool loop with a fixed script (search errors and
// error frequency, then the events around the earliest error found) and
// writes its final answer from a template filled with the tool results. It
// exists so the investigation pipeline (tools, authorization, tracing,
// citation checks, pages) can be exercised end to end; its "analysis" is not
// reasoning and says so. Enabled only by LOGSENSE_AI_PROVIDER=demo.
type Demo struct{}

func (Demo) Name() string  { return "demo" }
func (Demo) Model() string { return "scripted-no-llm" }

// Send answers according to how many tool rounds have happened.
func (Demo) Send(ctx context.Context, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, &Error{Kind: KindCanceled, Message: "cancelled"}
	}
	results := toolResultsByTurn(req.Messages)
	switch {
	case len(results) == 0 && !req.DisableTools:
		return demoTools("t1",
			"search_logs", `{"level":"ERROR","limit":10}`,
			"get_error_frequency", `{}`), nil
	case len(results) == 1 && !req.DisableTools:
		if id := earliestID(results[0]); id > 0 {
			return demoTools("t2", "get_related_events", fmt.Sprintf(`{"log_id":%d,"before_minutes":5,"after_minutes":1,"limit":10}`, id)), nil
		}
	}
	return Response{StopReason: StopEndTurn, Blocks: []Block{TextBlock(demoAnswer(results))}}, nil
}

func demoTools(prefix string, calls ...string) Response {
	resp := Response{StopReason: StopToolUse}
	for i := 0; i+1 < len(calls); i += 2 {
		resp.Blocks = append(resp.Blocks, Block{Type: BlockToolUse, ID: fmt.Sprintf("demo_%s_%d", prefix, i/2), Name: calls[i], Input: json.RawMessage(calls[i+1])})
	}
	return resp
}

// toolResultsByTurn returns, per user turn with tool results, the decoded
// JSON of each successful result.
func toolResultsByTurn(msgs []Message) [][]map[string]any {
	var out [][]map[string]any
	for _, m := range msgs {
		var turn []map[string]any
		has := false
		for _, b := range m.Blocks {
			if b.Type != BlockToolResult {
				continue
			}
			has = true
			if b.IsError {
				continue
			}
			start, end := strings.Index(b.Content, "{"), strings.LastIndex(b.Content, "}")
			if start < 0 || end < start {
				continue
			}
			var v map[string]any
			if json.Unmarshal([]byte(b.Content[start:end+1]), &v) == nil {
				turn = append(turn, v)
			}
		}
		if has {
			out = append(out, turn)
		}
	}
	return out
}

// earliestID is the last (oldest) entry of a newest-first search result.
func earliestID(turn []map[string]any) int64 {
	for _, r := range turn {
		if entries, ok := r["entries"].([]any); ok && len(entries) > 0 {
			if e, ok := entries[len(entries)-1].(map[string]any); ok {
				if id, ok := e["id"].(float64); ok {
					return int64(id)
				}
			}
		}
	}
	return 0
}

func entryLine(e map[string]any) string {
	id, _ := e["id"].(float64)
	return fmt.Sprintf("[log:%d] %v %v %v: %v", int64(id), e["timestamp"], e["level"], e["service"], e["message"])
}

func demoAnswer(results [][]map[string]any) string {
	var errorsFound, timeline []string
	total, peak := "unknown", ""
	for _, turn := range results {
		for _, r := range turn {
			if entries, ok := r["entries"].([]any); ok {
				for i, x := range entries {
					if e, ok := x.(map[string]any); ok && i < 5 {
						errorsFound = append(errorsFound, "- [Confirmed] "+entryLine(e))
					}
				}
			}
			if t, ok := r["total_errors"].(float64); ok {
				total = fmt.Sprint(int64(t))
				if p, ok := r["peak"].(map[string]any); ok {
					peak = fmt.Sprintf("%v (%v errors)", p["start"], p["count"])
				}
			}
			if before, ok := r["before"].([]any); ok {
				for _, x := range before {
					if e, ok := x.(map[string]any); ok {
						timeline = append(timeline, "- "+entryLine(e))
					}
				}
			}
		}
	}
	var b strings.Builder
	b.WriteString("## Summary\nDemo provider: this text was assembled by a fixed template from the tool results, not written by an AI model. ")
	fmt.Fprintf(&b, "The logs contain %s ERROR/FATAL entries", total)
	if peak != "" {
		fmt.Fprintf(&b, ", peaking at %s", peak)
	}
	b.WriteString(".\n\n## Observations\n")
	if len(errorsFound) == 0 {
		b.WriteString("- [Confirmed] No error entries were returned.\n")
	} else {
		b.WriteString("Most recent error entries returned by search_logs:\n" + strings.Join(errorsFound, "\n") + "\n")
	}
	b.WriteString("\n## Evidence\n")
	if len(timeline) == 0 {
		b.WriteString("- No surrounding events were retrieved.\n")
	} else {
		b.WriteString("Events before the earliest error in the search result (get_related_events):\n" + strings.Join(timeline, "\n") + "\n")
	}
	b.WriteString("\n## Likely root cause\nInsufficient evidence: the demo provider does not reason about the data. Configure an Anthropic API key for a real analysis.\n- [Insufficiently supported] No cause is proposed; the events listed under Evidence are only the ones that happened first.\n")
	b.WriteString("\n## Confidence\nLow - no analysis was performed.\n")
	b.WriteString("\n## Recommended actions\n1. Review the cited entries in the log explorer.\n2. Set LOGSENSE_ANTHROPIC_API_KEY and unset LOGSENSE_AI_PROVIDER to run real investigations.\n")
	return b.String()
}
