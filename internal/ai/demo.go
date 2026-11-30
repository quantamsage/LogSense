package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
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
	if len(req.OutputSchema) > 0 {
		return Response{StopReason: StopEndTurn, Blocks: []Block{TextBlock(demoReport(req))}}, nil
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

// demoRecord is the part of an incident report request the demo reads.
type demoRecord struct {
	InvestigationID int64 `json:"investigation_id"`
	Evidence        []struct {
		ID        int64  `json:"id"`
		Timestamp string `json:"timestamp"`
		Level     string `json:"level"`
		Service   string `json:"service"`
		Message   string `json:"message"`
		Cited     bool   `json:"cited_in_analysis"`
	} `json:"verified_evidence"`
	TimeRange *struct {
		First string `json:"first"`
		Last  string `json:"last"`
	} `json:"evidence_time_range"`
}

// demoReport fills the incident report schema from the record in the request
// (the JSON between the first line starting with "{" and the last "}" of the first message): the
// error entries it lists become the evidence, their services the affected
// services and the evidence range the time period. Like the demo analysis it
// says that no model wrote it.
func demoReport(req Request) string {
	var rec demoRecord
	if len(req.Messages) > 0 && len(req.Messages[0].Blocks) > 0 {
		text := req.Messages[0].Blocks[0].Text
		if start, end := strings.Index(text, "\n{"), strings.LastIndex(text, "}"); start >= 0 && end > start {
			_ = json.Unmarshal([]byte(text[start+1:end+1]), &rec)
		}
	}
	type svc struct {
		Name   string `json:"name"`
		Impact string `json:"impact"`
	}
	type ev struct {
		LogID       int64  `json:"log_id"`
		Description string `json:"description"`
	}
	type pattern struct {
		Pattern     string   `json:"pattern"`
		Services    []string `json:"services"`
		Description string   `json:"description"`
	}
	errCount := map[string]int{}
	patterns := map[string]*pattern{}
	var order []string
	var evidence []ev
	var rootIDs []int64
	errTotal := 0
	for _, e := range rec.Evidence {
		if e.Level != "ERROR" && e.Level != "FATAL" {
			continue
		}
		errTotal++
		if e.Service != "" {
			errCount[e.Service]++
		}
		if len(evidence) < 8 {
			evidence = append(evidence, ev{LogID: e.ID, Description: fmt.Sprintf("%s %s in %s: %s", e.Timestamp, e.Level, orUnknown(e.Service), clipDemo(e.Message, 160))})
			if len(rootIDs) < 2 {
				rootIDs = append(rootIDs, e.ID)
			}
		}
		key := clipDemo(e.Message, 120)
		p, ok := patterns[key]
		if !ok {
			p = &pattern{Pattern: key, Services: []string{}}
			patterns[key] = p
			order = append(order, key)
		}
		if e.Service != "" && !containsDemo(p.Services, e.Service) {
			p.Services = append(p.Services, e.Service)
		}
	}
	var services []svc
	for name, n := range errCount {
		services = append(services, svc{Name: name, Impact: fmt.Sprintf("%d error entr%s in the retrieved evidence.", n, map[bool]string{true: "y", false: "ies"}[n == 1])})
	}
	sort.Slice(services, func(i, j int) bool { return services[i].Name < services[j].Name })
	var pats []pattern
	for i, k := range order {
		if i == 5 {
			break
		}
		pats = append(pats, *patterns[k])
		pats[len(pats)-1].Description = "Seen in the retrieved error entries."
	}
	period := map[string]string{"start": "", "end": "", "description": "No evidence entry has a timestamp."}
	if rec.TimeRange != nil {
		period = map[string]string{"start": rec.TimeRange.First, "end": rec.TimeRange.Last,
			"description": "The time range covered by the evidence the investigation retrieved."}
	}
	report := map[string]any{
		"title":             fmt.Sprintf("Demo report: %d error entries across %d services (investigation #%d)", errTotal, len(services), rec.InvestigationID),
		"executive_summary": "Demo provider: this report was assembled by a fixed template from the investigation's verified evidence, not written by an AI model. It lists the error entries the investigation retrieved and the services they came from; it does not determine a root cause.",
		"affected_services": nonNil(services),
		"time_period":       period,
		"log_evidence":      nonNil(evidence),
		"error_patterns":    nonNil(pats),
		"root_cause": map[string]any{
			"summary":          "Insufficient evidence: the demo provider does not reason about the data.",
			"evidence_level":   "insufficiently_supported",
			"evidence_log_ids": nonNil(rootIDs),
			"reasoning":        "The entries cited are the first error entries in the evidence, listed in time order. Configure an Anthropic API key for a real report.",
		},
		"impact": map[string]string{
			"operational": "Requests handled by the affected services logged errors during the period shown.",
			"business":    "Not determined: the logs do not show business impact and the demo provider does not infer it.",
		},
		"remediation": []map[string]string{
			{"step": "Review the evidence entries in the log explorer.", "priority": "immediate"},
			{"step": "Set LOGSENSE_ANTHROPIC_API_KEY and unset LOGSENSE_AI_PROVIDER to generate a real report.", "priority": "short_term"},
		},
		"confidence": "low",
	}
	b, _ := json.Marshal(report)
	return string(b)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown service"
	}
	return s
}

func clipDemo(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func containsDemo(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
