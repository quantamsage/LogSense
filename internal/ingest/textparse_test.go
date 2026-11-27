package ingest

import (
	"testing"
	"time"
)

var ref = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

type fields struct {
	ts                                      string // RFC3339 UTC, "" for none
	level, message, service, component, src string
	structured                              bool
}

func check(t *testing.T, line string, want fields) {
	t.Helper()
	e := ParseTextLine(line, 3, ref)
	ts := ""
	if !e.Timestamp.IsZero() {
		ts = e.Timestamp.Format(time.RFC3339Nano)
	}
	got := fields{ts, e.Level, e.Message, e.Service, e.Component, e.Source, e.Structured}
	if got != want {
		t.Errorf("ParseTextLine(%q)\n got  %+v\n want %+v", line, got, want)
	}
	if e.Raw != line || e.LineNumber != 3 {
		t.Errorf("raw/line number not preserved: %q %d", e.Raw, e.LineNumber)
	}
}

func TestApplicationFormat(t *testing.T) {
	check(t, "2026-11-20T09:14:03.120Z ERROR [payment-service] Charge failed: database timeout",
		fields{"2026-11-20T09:14:03.12Z", LevelError, "Charge failed: database timeout", "payment-service", "", "", true})
	check(t, "2026-11-20 09:14:03,120 [WARN] [db-service/pool] Connection pool 90% used",
		fields{"2026-11-20T09:14:03.12Z", LevelWarn, "Connection pool 90% used", "db-service", "pool", "", true})
	check(t, "2026-11-20 12:14:03+03:00 info [auth:jwt] - token verified",
		fields{"2026-11-20T09:14:03Z", LevelInfo, "token verified", "auth", "jwt", "", true})
	check(t, "2026/11/20 09:14:03 server started on :8080",
		fields{"2026-11-20T09:14:03Z", "", "server started on :8080", "", "", "", true})
}

func TestSyslogFormats(t *testing.T) {
	check(t, "<11>Nov 20 09:14:03 db-1 postgres[812]: could not connect to server",
		fields{"2026-11-20T09:14:03Z", LevelError, "could not connect to server", "postgres", "", "db-1", true})
	check(t, "Nov 20 09:14:03 gw-1 nginx: warning: upstream timed out",
		fields{"2026-11-20T09:14:03Z", LevelWarn, "warning: upstream timed out", "nginx", "", "gw-1", true})
	check(t, "<165>1 2026-11-20T09:14:03.120Z mail-1 notifier 42 SMTP - delivery deferred",
		fields{"2026-11-20T09:14:03.12Z", LevelInfo, "delivery deferred", "notifier", "SMTP", "mail-1", true})
}

func TestAccessLog(t *testing.T) {
	check(t, `10.0.0.7 - - [20/Nov/2026:09:14:03 +0000] "POST /api/payments HTTP/1.1" 500 312 "-" "curl/8.0"`,
		fields{"2026-11-20T09:14:03Z", LevelError, "POST /api/payments HTTP/1.1 500", "", "access-log", "10.0.0.7", true})
	check(t, `10.0.0.8 - alice [20/Nov/2026:09:14:03 +0000] "GET /login HTTP/1.1" 401 0`,
		fields{"2026-11-20T09:14:03Z", LevelWarn, "GET /login HTTP/1.1 401", "", "access-log", "10.0.0.8", true})
}

func TestLogfmt(t *testing.T) {
	check(t, `time=2026-11-20T09:14:03Z level=warning msg="login failed for user" service=auth-service component=login host=a-1 user=bob`,
		fields{"2026-11-20T09:14:03Z", LevelWarn, "login failed for user", "auth-service", "login", "a-1", true})
	check(t, `level=50 msg="numeric \"level\""`,
		fields{"", LevelError, `numeric "level"`, "", "", "", true})
	// Prose that merely contains "=" is not logfmt.
	check(t, `user=alice logged in from home`,
		fields{"", "", "user=alice logged in from home", "", "", "", false})
	// key=value pairs without any known field are not treated as logfmt.
	check(t, `a=1 b=2`, fields{"", "", "a=1 b=2", "", "", "", false})
}

func TestLevelPrefixes(t *testing.T) {
	check(t, "ERROR: disk full", fields{"", LevelError, "disk full", "", "", "", true})
	check(t, "[warn] retrying in 5s", fields{"", LevelWarn, "retrying in 5s", "", "", "", true})
	check(t, "CRITICAL:payments.worker:queue stalled", fields{"", LevelFatal, "queue stalled", "", "payments.worker", "", true})
	// Ordinary sentences starting with a level-like word stay unstructured.
	check(t, "Error connecting is a common phrase", fields{"", "", "Error connecting is a common phrase", "", "", "", false})
}

func TestJSONLineInTextFile(t *testing.T) {
	check(t, `{"level":"error","msg":"from json","service":"api"}`,
		fields{"", LevelError, "from json", "api", "", "", true})
	// Broken JSON in a text file is kept as an unstructured line.
	check(t, `{"level":"error",`, fields{"", "", `{"level":"error",`, "", "", "", false})
}

func TestUnstructuredFallback(t *testing.T) {
	for _, line := range []string{"just some words", "*** banner ***", "12345"} {
		check(t, line, fields{"", "", line, "", "", "", false})
	}
}

func TestIsContinuation(t *testing.T) {
	for line, want := range map[string]bool{
		"\tat com.example.Pay.charge(Pay.java:42)":   true,
		"    at handler (server.js:10:5)":            true,
		"Caused by: java.net.SocketTimeoutException": true,
		"   ":                       false,
		"":                          false,
		"2026-11-20 ERROR next one": false,
	} {
		if got := IsContinuation(line); got != want {
			t.Errorf("IsContinuation(%q) = %v", line, got)
		}
	}
}
