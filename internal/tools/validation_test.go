package tools

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDefinitionsAreStrictSchemas(t *testing.T) {
	if len(definitions) != 8 || len(toolOrder) != 8 {
		t.Fatalf("%d definitions, %d in order", len(definitions), len(toolOrder))
	}
	for _, name := range toolOrder {
		d, ok := definitions[name]
		if !ok || d.Name != name || len(d.Description) < 40 {
			t.Fatalf("definition %q: %+v", name, d)
		}
		var s struct {
			Type                 string                     `json:"type"`
			Properties           map[string]json.RawMessage `json:"properties"`
			Required             []string                   `json:"required"`
			AdditionalProperties *bool                      `json:"additionalProperties"`
		}
		if err := json.Unmarshal(d.InputSchema, &s); err != nil {
			t.Fatal(err)
		}
		if s.Type != "object" || s.AdditionalProperties == nil || *s.AdditionalProperties || len(s.Properties) == 0 {
			t.Errorf("%s: schema must be a closed object: %s", name, d.InputSchema)
		}
		for _, r := range s.Required {
			if _, ok := s.Properties[r]; !ok {
				t.Errorf("%s: required %q not in properties", name, r)
			}
		}
		// No tool may accept anything that could select a user or run SQL.
		for prop := range s.Properties {
			for _, bad := range []string{"user", "sql", "table", "where"} {
				if strings.Contains(prop, bad) {
					t.Errorf("%s exposes property %q", name, prop)
				}
			}
		}
	}
	want := map[string][]string{
		SearchLogs:          {"query", "level", "service", "component", "start_time", "end_time", "limit"},
		GetLogDetails:       {"log_id"},
		GetErrorFrequency:   {"start_time", "end_time", "service", "interval"},
		GetServiceLogs:      {"service", "start_time", "end_time", "level", "limit"},
		CompareErrorPeriods: {"first_period_start", "first_period_end", "second_period_start", "second_period_end", "service"},
		GetRelatedEvents:    {"log_id", "before_minutes", "after_minutes", "limit"},
		GetTopErrorPatterns: {"service", "start_time", "end_time", "limit"},
		GetRequestTrace:     {"request_id", "limit"},
	}
	for name, props := range want {
		var s struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		json.Unmarshal(definitions[name].InputSchema, &s)
		if len(s.Properties) != len(props) {
			t.Errorf("%s: %d properties, want %v", name, len(s.Properties), props)
		}
		for _, p := range props {
			if _, ok := s.Properties[p]; !ok {
				t.Errorf("%s: missing parameter %q", name, p)
			}
		}
	}
}

func TestDecodeArgs(t *testing.T) {
	type args struct {
		Query string `json:"query"`
		Limit *int   `json:"limit"`
		ID    *int64 `json:"log_id"`
	}
	cases := []struct {
		in   string
		want string // substring of the error; "" for success
	}{
		{``, ""},
		{`null`, ""},
		{`{}`, ""},
		{` {"query":"x","limit":5} `, ""},
		{`{"query":"x","limit":null}`, ""},
		{`{"query":`, "not valid JSON"},
		{`{"query":"x"} {"query":"y"}`, "not valid JSON"},
		{`[1,2]`, "must be a JSON object"},
		{`"text"`, "must be a JSON object"},
		{`42`, "must be a JSON object"},
		{`{"query":5}`, `argument "query" must be a string`},
		{`{"limit":"10"}`, `argument "limit" must be an integer`},
		{`{"limit":2.5}`, `argument "limit" must be an integer`},
		{`{"limit":true}`, `argument "limit" must be an integer`},
		{`{"log_id":99999999999999999999999}`, `argument "log_id" must be an integer`},
		{`{"user_id":2}`, `unknown argument "user_id"`},
		{`{"query":"x","sql":"DROP TABLE logs"}`, `unknown argument "sql"`},
		{`{"Query":"x"}`, ""}, // encoding/json matches field names case-insensitively
		{`{"query":"` + strings.Repeat("a", MaxArgumentBytes) + `"}`, "at most"},
	}
	for _, tc := range cases {
		var a args
		err := decodeArgs(json.RawMessage(tc.in), &a)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%.40q: unexpected error %v", tc.in, err)
			}
			continue
		}
		var te *Error
		if !errors.As(err, &te) || te.Code != CodeInvalidArguments || !strings.Contains(te.Message, tc.want) {
			t.Errorf("%.40q: error %v, want %q", tc.in, err, tc.want)
		}
	}
}

func TestArgumentHelpers(t *testing.T) {
	if l, err := level("error"); err != nil || l != "ERROR" {
		t.Errorf("level(error) = %q %v", l, err)
	}
	for _, bad := range []string{"WARNING", "critical", "ERROR' OR 1=1 --"} {
		if _, err := level(bad); err == nil {
			t.Errorf("level %q accepted", bad)
		}
	}
	one, fifty, zero, big := 1, 50, 0, 51
	for _, tc := range []struct {
		p    *int
		want int
		ok   bool
	}{{nil, DefaultLimit, true}, {&one, 1, true}, {&fifty, 50, true}, {&zero, 0, false}, {&big, 0, false}} {
		got, err := limit(tc.p, DefaultLimit, MaxLimit)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("limit(%v) = %d %v", tc.p, got, err)
		}
	}
	if _, _, err := timeRange("start_time", "end_time", "2026-11-20T10:00:00Z", "2026-11-20T09:00:00Z"); err == nil {
		t.Error("reversed range accepted")
	}
	for _, bad := range []string{"yesterday", "2026-13-01", "2026-11-20T25:00", "'; DROP TABLE logs; --", strings.Repeat("9", 100)} {
		if _, err := parseTime("start_time", bad); err == nil || !strings.Contains(err.Error(), "start_time") {
			t.Errorf("time %q: %v", bad, err)
		}
	}
	if ts, err := parseTime("t", "2026-11-20T09:15:00+02:00"); err != nil || ts.Hour() != 7 {
		t.Errorf("zone conversion: %v %v", ts, err)
	}
	if _, err := nameArg("service", " ", true); err == nil {
		t.Error("blank required name accepted")
	}
	if _, err := nameArg("service", strings.Repeat("x", 201), false); err == nil {
		t.Error("overlong name accepted")
	}
	if _, err := nameArg("service", "a\x00b", false); err == nil {
		t.Error("NUL accepted")
	}
}

func TestClip(t *testing.T) {
	s, cut := clip("héllo wörld", 5)
	if s != "héllo…" || !cut {
		t.Errorf("clip = %q %v", s, cut)
	}
	if s, cut := clip("short", 10); s != "short" || cut {
		t.Errorf("clip short = %q %v", s, cut)
	}
}
