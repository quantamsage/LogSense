package investigation

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// DescribeStep turns a recorded tool call into a short plain-language label
// for the progress list, e.g. "Searched ERROR logs for 'timeout' in
// payment-service: 30 matches". Arguments and results come from the model
// and from logs, so callers must still escape the label when rendering it.
func DescribeStep(c ToolCall) string {
	args := decodeObject(c.Arguments)
	res := decodeObject(c.Result)
	label := describeAction(c.ToolName, args)
	switch {
	case !c.Counted && c.Error != "":
		return label + " (not run: the tool-call limit was reached)"
	case c.Error != "":
		code, _, _ := strings.Cut(c.Error, ":")
		return label + " (failed: " + strings.ReplaceAll(code, "_", " ") + ")"
	}
	if r := describeResult(c.ToolName, res); r != "" {
		return label + ": " + r
	}
	return label
}

func describeAction(tool string, a map[string]any) string {
	scope := func() string {
		var parts []string
		if s := str(a, "service"); s != "" {
			parts = append(parts, "in "+s)
		}
		if s := str(a, "component"); s != "" {
			parts = append(parts, "component "+s)
		}
		if t := timeRangeLabel(str(a, "start_time"), str(a, "end_time")); t != "" {
			parts = append(parts, t)
		}
		if len(parts) == 0 {
			return ""
		}
		return " " + strings.Join(parts, ", ")
	}
	switch tool {
	case "search_logs":
		what := "logs"
		if l := str(a, "level"); l != "" {
			what = strings.ToUpper(l) + " logs"
		}
		q := ""
		if s := str(a, "query"); s != "" {
			q = " for '" + clipLabel(s, 60) + "'"
		}
		return "Searched " + what + q + scope()
	case "get_log_details":
		return "Opened log entry " + num(a, "log_id")
	case "get_error_frequency":
		iv := str(a, "interval")
		if iv == "" {
			iv = "time bucket"
		}
		return "Counted errors per " + iv + scope()
	case "get_service_logs":
		what := "recent logs"
		if l := str(a, "level"); l != "" {
			what = "recent " + strings.ToUpper(l) + " logs"
		}
		svc := str(a, "service")
		rest := ""
		if t := timeRangeLabel(str(a, "start_time"), str(a, "end_time")); t != "" {
			rest = " " + t
		}
		return "Read " + what + " from " + svc + rest
	case "compare_error_periods":
		s := "Compared errors in " + timeRangeLabel(str(a, "first_period_start"), str(a, "first_period_end")) +
			" with " + timeRangeLabel(str(a, "second_period_start"), str(a, "second_period_end"))
		if svc := str(a, "service"); svc != "" {
			s += " in " + svc
		}
		return s
	case "get_related_events":
		before, after := "5", "5"
		if _, ok := a["before_minutes"]; ok {
			before = num(a, "before_minutes")
		}
		if _, ok := a["after_minutes"]; ok {
			after = num(a, "after_minutes")
		}
		return fmt.Sprintf("Looked at events %s min before and %s min after log entry %s", before, after, num(a, "log_id"))
	case "get_top_error_patterns":
		return "Grouped errors into recurring message patterns" + scope()
	case "get_request_trace":
		return "Traced request '" + clipLabel(str(a, "request_id"), 60) + "' across services"
	}
	return "Called " + clipLabel(tool, 60)
}

func describeResult(tool string, r map[string]any) string {
	if r == nil {
		return ""
	}
	switch tool {
	case "search_logs", "get_service_logs":
		n := num(r, "matched_total")
		if n == "1" {
			return "1 match"
		}
		return n + " matches"
	case "get_log_details":
		return strings.TrimSpace(str(r, "level") + " " + str(r, "service"))
	case "get_error_frequency":
		s := num(r, "total_errors") + " errors"
		if p, ok := r["peak"].(map[string]any); ok {
			s += ", peak " + num(p, "count") + " at " + shortTime(str(p, "start"))
		}
		return s
	case "compare_error_periods":
		first, _ := r["first_period"].(map[string]any)
		second, _ := r["second_period"].(map[string]any)
		ch, _ := r["error_change"].(map[string]any)
		s := num(first, "errors") + " → " + num(second, "errors") + " errors"
		if ch != nil {
			if p, ok := ch["percent"].(float64); ok && p != 0 {
				s += fmt.Sprintf(" (%+g%%)", p)
			} else if t := str(ch, "trend"); t != "" {
				s += " (" + t + ")"
			}
		}
		return s
	case "get_related_events":
		b, _ := r["before"].([]any)
		a, _ := r["after"].([]any)
		return fmt.Sprintf("%d before, %d after", len(b), len(a))
	case "get_top_error_patterns":
		p, _ := r["patterns"].([]any)
		return fmt.Sprintf("%d patterns", len(p))
	case "get_request_trace":
		svcs, _ := r["services"].([]any)
		return fmt.Sprintf("%s entries in %d services", num(r, "matched_total"), len(svcs))
	}
	return ""
}

func decodeObject(s string) map[string]any {
	if s == "" {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) != nil {
		return nil
	}
	return m
}

func str(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	s, _ := m[k].(string)
	return strings.TrimSpace(s)
}

func num(m map[string]any, k string) string {
	if m == nil {
		return "?"
	}
	switch v := m[k].(type) {
	case float64:
		return fmt.Sprintf("%g", v)
	case string:
		return clipLabel(v, 20)
	}
	return "?"
}

// shortTime shows an ISO timestamp as "2026-11-20 09:15".
func shortTime(s string) string {
	s = strings.Replace(s, "T", " ", 1)
	if len(s) >= 16 {
		return s[:16]
	}
	return s
}

func timeRangeLabel(start, end string) string {
	switch {
	case start != "" && end != "":
		return shortTime(start) + " to " + shortTime(end)
	case start != "":
		return "from " + shortTime(start)
	case end != "":
		return "until " + shortTime(end)
	}
	return ""
}

func clipLabel(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
