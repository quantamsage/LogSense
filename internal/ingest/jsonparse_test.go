package ingest

import (
	"strings"
	"testing"
	"time"
)

func mustJSON(t *testing.T, raw string) Entry {
	t.Helper()
	e, err := ParseJSONRecord([]byte(raw), 7)
	if err != nil {
		t.Fatalf("ParseJSONRecord(%s): %v", raw, err)
	}
	return e
}

func TestJSONStandardFields(t *testing.T) {
	raw := `{"timestamp":"2026-11-20T09:14:03.120Z","level":"error","message":"database timeout","service":"payment-service","component":"db-pool","source":"pay-1","request_id":"r-1"}`
	e := mustJSON(t, raw)
	want := Entry{
		LineNumber: 7,
		Timestamp:  time.Date(2026, 11, 20, 9, 14, 3, 120_000_000, time.UTC),
		Level:      LevelError, Message: "database timeout", Service: "payment-service",
		Component: "db-pool", Source: "pay-1", Raw: raw, Structured: true,
	}
	if e != want {
		t.Fatalf("got %+v\nwant %+v", e, want)
	}
}

func TestJSONAliases(t *testing.T) {
	cases := []struct {
		raw                                    string
		level, msg, service, component, source string
	}{
		{`{"@timestamp":"2026-11-20T09:00:00Z","severity":"WARNING","msg":"slow","app":"gateway","logger":"http","host":"gw-1"}`,
			LevelWarn, "slow", "gateway", "http", "gw-1"},
		{`{"time":"2026-11-20T09:00:00Z","lvl":"crit","event":"boom","application":"auth","module":"jwt","hostname":"a-2"}`,
			LevelFatal, "boom", "auth", "jwt", "a-2"},
		{`{"ts":1795165200,"LEVEL":"Info","Message":"hi","Service":"x","Category":"y","File":"main.go:12"}`,
			LevelInfo, "hi", "x", "y", "main.go:12"},
		// ECS-style nested fields
		{`{"@timestamp":"2026-11-20T09:00:00Z","log":{"level":"error","logger":"db"},"message":"m","service":{"name":"pay"},"host":{"name":"h1"}}`,
			LevelError, "m", "pay", "db", "h1"},
	}
	for _, tc := range cases {
		e := mustJSON(t, tc.raw)
		got := []string{e.Level, e.Message, e.Service, e.Component, e.Source}
		want := []string{tc.level, tc.msg, tc.service, tc.component, tc.source}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%s\n field %d = %q, want %q", tc.raw, i, got[i], want[i])
			}
		}
		if e.Timestamp.IsZero() {
			t.Errorf("%s: timestamp not parsed", tc.raw)
		}
	}
}

func TestJSONNumericLevelsAndEpochs(t *testing.T) {
	e := mustJSON(t, `{"time":1795166043120,"level":50,"msg":"pino style","name":"api"}`)
	if e.Level != LevelError || e.Service != "api" {
		t.Fatalf("pino record: %+v", e)
	}
	if !e.Timestamp.Equal(time.Date(2026, 11, 20, 9, 14, 3, 120_000_000, time.UTC)) {
		t.Fatalf("epoch ms: %v", e.Timestamp)
	}
	if e := mustJSON(t, `{"level":3,"msg":"syslog numeric"}`); e.Level != LevelError {
		t.Fatalf("syslog numeric level: %q", e.Level)
	}
}

func TestJSONMissingAndOddFields(t *testing.T) {
	e := mustJSON(t, `{"foo": "bar", "count": 3}`)
	if e.Level != "" || !e.Timestamp.IsZero() || e.Service != "" {
		t.Fatalf("unexpected fields: %+v", e)
	}
	if e.Message != `{"foo":"bar","count":3}` {
		t.Fatalf("message should fall back to the record: %q", e.Message)
	}

	e = mustJSON(t, `{"level":"verbose-ish","time":"not a time","message":{"nested":true},"msg":"text wins","service":42}`)
	if e.Level != "" || !e.Timestamp.IsZero() {
		t.Fatalf("unknown values should be empty: %+v", e)
	}
	if e.Message != "text wins" || e.Service != "42" {
		t.Fatalf("message/service: %+v", e)
	}
	if e := mustJSON(t, `{"message":null,"msg":"second alias"}`); e.Message != "second alias" {
		t.Fatalf("null alias not skipped: %q", e.Message)
	}
}

func TestJSONRejectsInvalidRecords(t *testing.T) {
	for raw, want := range map[string]string{
		`{"level":"info",`: "invalid JSON",
		`not json`:         "invalid JSON",
		`[1,2,3]`:          "expected a JSON object",
		`"just a string"`:  "expected a JSON object",
		`{"a":1} {"b":2}`:  "unexpected data",
		`{"a":1}garbage`:   "invalid JSON",
	} {
		_, err := ParseJSONRecord([]byte(raw), 1)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", raw, err, want)
		}
	}
}

func TestJSONLongAndInvalidUTF8Values(t *testing.T) {
	long := strings.Repeat("s", 500)
	e := mustJSON(t, `{"msg":"ok","service":"`+long+`"}`)
	if len(e.Service) > maxFieldLen+len("…") {
		t.Fatalf("service not capped: %d", len(e.Service))
	}
	e = mustJSON(t, "{\"msg\":\"bad \xff byte\"}")
	if !strings.Contains(e.Message, "�") {
		t.Fatalf("invalid UTF-8 not repaired: %q", e.Message)
	}
}
