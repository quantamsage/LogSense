package tools

import "encoding/json"

// Tool names.
const (
	SearchLogs          = "search_logs"
	GetLogDetails       = "get_log_details"
	GetErrorFrequency   = "get_error_frequency"
	GetServiceLogs      = "get_service_logs"
	CompareErrorPeriods = "compare_error_periods"
	GetRelatedEvents    = "get_related_events"
)

var toolOrder = []string{SearchLogs, GetLogDetails, GetErrorFrequency, GetServiceLogs, CompareErrorPeriods, GetRelatedEvents}

// Shared schema fragments. Every object sets additionalProperties: false, and
// the server enforces the same rules (types, ranges, enums) independently of
// the schema, since the model's arguments are untrusted.
const (
	timeDesc  = "ISO 8601 time, e.g. 2026-11-20T09:15:00Z. Times without a zone are UTC."
	levelEnum = `["DEBUG", "INFO", "WARN", "ERROR", "FATAL"]`
)

var definitions = map[string]Definition{
	SearchLogs: {
		Name: SearchLogs,
		Description: "Search the user's log entries. Use it to find specific errors, request IDs, messages or " +
			"activity in a time window. Filters combine (AND). Returns the newest matching entries first, " +
			"with the total number of matches. Messages longer than 300 characters are shortened; use " +
			"get_log_details for the full entry.",
		InputSchema: schema(`{
			"type": "object",
			"properties": {
				"query": {"type": "string", "description": "Case-insensitive literal substring of the message or original line (no wildcards or operators). At most 200 characters."},
				"level": {"type": "string", "enum": ` + levelEnum + `, "description": "Only entries with this severity."},
				"service": {"type": "string", "description": "Exact service name."},
				"component": {"type": "string", "description": "Exact component name."},
				"start_time": {"type": "string", "description": "Inclusive start. ` + timeDesc + `"},
				"end_time": {"type": "string", "description": "Exclusive end. ` + timeDesc + `"},
				"limit": {"type": "integer", "minimum": 1, "maximum": 50, "description": "Entries to return (default 20, at most 50)."}
			},
			"additionalProperties": false
		}`),
	},
	GetLogDetails: {
		Name: GetLogDetails,
		Description: "Get every field of one log entry, including its original raw line (up to 8,000 characters) " +
			"and the file and line it came from. Use it when a list result is shortened or you need exact details.",
		InputSchema: schema(`{
			"type": "object",
			"properties": {
				"log_id": {"type": "integer", "minimum": 1, "description": "The id of a log entry returned by another tool."}
			},
			"required": ["log_id"],
			"additionalProperties": false
		}`),
	},
	GetErrorFrequency: {
		Name: GetErrorFrequency,
		Description: "Count ERROR and FATAL entries per time bucket, to see when errors started, peaked or stopped. " +
			"Without times it covers all of the user's dated logs. Without an interval it picks one that keeps " +
			"the series readable. At most 180 buckets: choose a larger interval for long ranges.",
		InputSchema: schema(`{
			"type": "object",
			"properties": {
				"start_time": {"type": "string", "description": "Inclusive start. ` + timeDesc + `"},
				"end_time": {"type": "string", "description": "Exclusive end. ` + timeDesc + `"},
				"service": {"type": "string", "description": "Only this service (exact name)."},
				"interval": {"type": "string", "enum": ["minute", "hour", "day"], "description": "Bucket size."}
			},
			"additionalProperties": false
		}`),
	},
	GetServiceLogs: {
		Name: GetServiceLogs,
		Description: "Get recent log entries of one service, newest first, optionally filtered by severity and time. " +
			"Use it to see what a particular service was doing.",
		InputSchema: schema(`{
			"type": "object",
			"properties": {
				"service": {"type": "string", "description": "Exact service name (required)."},
				"start_time": {"type": "string", "description": "Inclusive start. ` + timeDesc + `"},
				"end_time": {"type": "string", "description": "Exclusive end. ` + timeDesc + `"},
				"level": {"type": "string", "enum": ` + levelEnum + `, "description": "Only entries with this severity."},
				"limit": {"type": "integer", "minimum": 1, "maximum": 50, "description": "Entries to return (default 20, at most 50)."}
			},
			"required": ["service"],
			"additionalProperties": false
		}`),
	},
	CompareErrorPeriods: {
		Name: CompareErrorPeriods,
		Description: "Compare error activity (ERROR + FATAL) between two time periods, e.g. the last hour against " +
			"the hour before. Returns counts for each period and the change from the first period to the second. " +
			"When the first period has no errors the percentage change is null (no baseline).",
		InputSchema: schema(`{
			"type": "object",
			"properties": {
				"first_period_start": {"type": "string", "description": "Baseline period start (inclusive). ` + timeDesc + `"},
				"first_period_end": {"type": "string", "description": "Baseline period end (exclusive). ` + timeDesc + `"},
				"second_period_start": {"type": "string", "description": "Compared period start (inclusive). ` + timeDesc + `"},
				"second_period_end": {"type": "string", "description": "Compared period end (exclusive). ` + timeDesc + `"},
				"service": {"type": "string", "description": "Only this service (exact name)."}
			},
			"required": ["first_period_start", "first_period_end", "second_period_start", "second_period_end"],
			"additionalProperties": false
		}`),
	},
	GetRelatedEvents: {
		Name: GetRelatedEvents,
		Description: "Get the events across all services shortly before and after one log entry, in time order. " +
			"Use it to find what happened immediately before an error (the likely trigger) and what followed. " +
			"Entries without a timestamp return the adjacent lines of the same file instead.",
		InputSchema: schema(`{
			"type": "object",
			"properties": {
				"log_id": {"type": "integer", "minimum": 1, "description": "The id of the entry to look around."},
				"before_minutes": {"type": "integer", "minimum": 0, "maximum": 240, "description": "Minutes before the entry to include (default 5)."},
				"after_minutes": {"type": "integer", "minimum": 0, "maximum": 240, "description": "Minutes after the entry to include (default 5)."},
				"limit": {"type": "integer", "minimum": 1, "maximum": 50, "description": "Most events to return, split between before and after (default 20)."}
			},
			"required": ["log_id"],
			"additionalProperties": false
		}`),
	},
}

// schema compacts and validates a JSON schema literal at startup.
func schema(s string) json.RawMessage {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		panic("tools: invalid schema: " + err.Error())
	}
	b, _ := json.Marshal(v)
	return b
}
