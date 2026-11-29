package investigation

import "testing"

func TestDescribeStep(t *testing.T) {
	cases := []struct {
		call ToolCall
		want string
	}{
		{ToolCall{ToolName: "search_logs", Counted: true, Arguments: `{"query":"timeout","service":"payment-service","level":"error"}`,
			Result: `{"matched_total":30,"entries":[]}`},
			"Searched ERROR logs for 'timeout' in payment-service: 30 matches"},
		{ToolCall{ToolName: "search_logs", Counted: true, Arguments: `{"start_time":"2026-11-20T09:00:00Z","end_time":"2026-11-20T10:00:00Z"}`,
			Result: `{"matched_total":1}`},
			"Searched logs 2026-11-20 09:00 to 2026-11-20 10:00: 1 match"},
		{ToolCall{ToolName: "get_error_frequency", Counted: true, Arguments: `{"interval":"minute"}`,
			Result: `{"total_errors":120,"peak":{"start":"2026-11-20T09:26:00.000Z","count":45}}`},
			"Counted errors per minute: 120 errors, peak 45 at 2026-11-20 09:26"},
		{ToolCall{ToolName: "compare_error_periods", Counted: true,
			Arguments: `{"first_period_start":"2026-11-20T08:00:00Z","first_period_end":"2026-11-20T09:00:00Z","second_period_start":"2026-11-20T09:00:00Z","second_period_end":"2026-11-20T10:00:00Z","service":"api-gateway"}`,
			Result:    `{"first_period":{"errors":3},"second_period":{"errors":45},"error_change":{"absolute":42,"percent":1400,"trend":"increase"}}`},
			"Compared errors in 2026-11-20 08:00 to 2026-11-20 09:00 with 2026-11-20 09:00 to 2026-11-20 10:00 in api-gateway: 3 → 45 errors (+1400%)"},
		{ToolCall{ToolName: "get_related_events", Counted: true, Arguments: `{"log_id":341,"before_minutes":10}`,
			Result: `{"before":[{},{}],"after":[{}]}`},
			"Looked at events 10 min before and 5 min after log entry 341: 2 before, 1 after"},
		{ToolCall{ToolName: "get_service_logs", Counted: true, Arguments: `{"service":"auth-service","level":"WARN"}`, Result: `{"matched_total":4}`},
			"Read recent WARN logs from auth-service: 4 matches"},
		{ToolCall{ToolName: "get_log_details", Counted: true, Arguments: `{"log_id":"seven"}`, Error: "invalid_arguments: log_id must be an integer"},
			"Opened log entry seven (failed: invalid arguments)"},
		{ToolCall{ToolName: "search_logs", Counted: false, Arguments: `{}`, Error: "limit_reached: not executed"},
			"Searched logs (not run: the tool-call limit was reached)"},
		{ToolCall{ToolName: "drop_database", Counted: true, Arguments: `{invalid`, Error: "unknown_tool: no"},
			"Called drop_database (failed: unknown tool)"},
	}
	for _, c := range cases {
		if got := DescribeStep(c.call); got != c.want {
			t.Errorf("%s:\n got  %q\n want %q", c.call.ToolName, got, c.want)
		}
	}
}
