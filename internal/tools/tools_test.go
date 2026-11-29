package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"logsense/internal/ingest"
	"logsense/internal/logstore"
)

// The sample files are deterministic and loaded in name order, so IDs and
// counts are stable. They match the figures pinned in logstore's tests
// (474 entries, 64 ERROR+FATAL, peak of 11 errors at 09:26).

func TestSearchLogsSamples(t *testing.T) {
	f := newFixture(t)
	var r listResult
	res := f.run(t, f.userA, SearchLogs, `{"query":"timeout","limit":3}`, &r)
	if r.MatchedTotal != 30 || r.Returned != 3 || !r.Truncated || len(r.Entries) != 3 || r.Order != "newest first" {
		t.Fatalf("timeout search: %+v", r)
	}
	if r.Entries[0].ID != 399 || r.Entries[1].ID != 348 || r.Entries[2].ID != 347 {
		t.Fatalf("ids %v", res.LogIDs)
	}
	if fmt.Sprint(res.LogIDs) != "[399 348 347]" || res.Summary != "3 of 30 matching entries" || !res.Truncated {
		t.Fatalf("result meta %+v", res)
	}

	f.run(t, f.userA, SearchLogs, `{"level":"fatal"}`, &r)
	if r.MatchedTotal != 1 || r.Entries[0].ID != 446 || r.Entries[0].Service != "notification-service" ||
		!strings.Contains(r.Entries[0].Message, "notification worker crashed") || r.Truncated {
		t.Fatalf("fatal: %+v", r)
	}

	// Filters combine: errors of one service and component in a time window.
	f.run(t, f.userA, SearchLogs, `{"level":"ERROR","service":"payment-service","component":"charge",
		"start_time":"2026-11-20T09:26:00Z","end_time":"2026-11-20T09:27:00Z"}`, &r)
	if r.MatchedTotal == 0 || r.MatchedTotal >= 14 {
		t.Fatalf("combined filter matched %d", r.MatchedTotal)
	}
	for _, e := range r.Entries {
		if e.Level != "ERROR" || e.Service != "payment-service" || e.Timestamp < "2026-11-20T09:26" || e.Timestamp >= "2026-11-20T09:27" {
			t.Fatalf("entry outside the filter: %+v", e)
		}
	}

	// Request IDs inside the raw line are searchable; the default limit is 20.
	f.run(t, f.userA, SearchLogs, `{"query":"req-1264"}`, &r)
	if r.MatchedTotal < 2 {
		t.Fatalf("request id search: %+v", r)
	}
	f.run(t, f.userA, SearchLogs, `{}`, &r)
	if r.MatchedTotal != 474 || len(r.Entries) != DefaultLimit {
		t.Fatalf("unfiltered: total %d, %d entries", r.MatchedTotal, len(r.Entries))
	}
}

func TestGetServiceLogsSamples(t *testing.T) {
	f := newFixture(t)
	var r listResult
	f.run(t, f.userA, GetServiceLogs, `{"service":"payment-service","level":"ERROR","limit":2}`, &r)
	if r.MatchedTotal != 14 || len(r.Entries) != 2 || r.Entries[0].ID != 348 || r.Entries[1].ID != 345 {
		t.Fatalf("payment errors: %+v", r)
	}
	f.run(t, f.userA, GetServiceLogs, `{"service":"database-service","level":"ERROR","limit":50}`, &r)
	// 14 query timeouts, the pool-exhausted line and the syslog "FATAL:" line
	// (syslog severity err, so stored as ERROR).
	if r.MatchedTotal != 16 || len(r.Entries) != 16 || r.Truncated {
		t.Fatalf("database errors: %+v", r)
	}
	// A misspelt service returns no entries and lists the real names.
	f.run(t, f.userA, GetServiceLogs, `{"service":"payments"}`, &r)
	if r.MatchedTotal != 0 || len(r.KnownServices) != 5 || r.KnownServices[0] != "api-gateway" || r.Note == "" {
		t.Fatalf("unknown service: %+v", r)
	}
}

func TestGetLogDetailsSamples(t *testing.T) {
	f := newFixture(t)
	var d detailResult
	res := f.run(t, f.userA, GetLogDetails, `{"log_id":5}`, &d)
	want := detailResult{ID: 5, Timestamp: "2026-11-20T09:01:17.797Z", Level: "INFO", Service: "api-gateway",
		Component: "http", Message: "GET /api/orders 200 34ms request_id=req-1006",
		RawContent: "2026-11-20T09:01:17.797Z INFO [api-gateway/http] GET /api/orders 200 34ms request_id=req-1006",
		Structured: true, UploadID: 1, File: "api-gateway.log", LineNumber: 5}
	if d != want || fmt.Sprint(res.LogIDs) != "[5]" {
		t.Fatalf("got %+v", d)
	}
	f.fail(t, f.userA, GetLogDetails, `{"log_id":999999}`, CodeNotFound)
}

func TestGetErrorFrequencySamples(t *testing.T) {
	f := newFixture(t)
	var r frequencyResult
	f.run(t, f.userA, GetErrorFrequency, `{}`, &r)
	if r.Interval != "minute" || len(r.Buckets) != 61 || r.TotalErrors != 64 || r.Peak == nil ||
		r.Peak.Start != "2026-11-20T09:26:00.000Z" || r.Peak.Count != 11 {
		t.Fatalf("all data: interval %s, %d buckets, %d errors, peak %+v", r.Interval, len(r.Buckets), r.TotalErrors, r.Peak)
	}
	if r.Buckets[22].Start != "2026-11-20T09:22:00.000Z" || r.Buckets[22].Count != 10 || r.Buckets[21].Count != 0 {
		t.Fatalf("errors start at 09:22: %+v %+v", r.Buckets[21], r.Buckets[22])
	}

	f.run(t, f.userA, GetErrorFrequency, `{"interval":"hour"}`, &r)
	if len(r.Buckets) != 2 || r.Buckets[0].Count != 64 || r.Buckets[1].Count != 0 {
		t.Fatalf("hourly: %+v", r.Buckets)
	}

	f.run(t, f.userA, GetErrorFrequency, `{"service":"database-service","start_time":"2026-11-20T09:20:00Z","end_time":"2026-11-20T09:30:00Z"}`, &r)
	if r.Interval != "minute" || len(r.Buckets) != 10 || r.Service != "database-service" || r.TotalErrors == 0 || r.TotalErrors > 16 {
		t.Fatalf("database window: %+v", r)
	}

	// Too many buckets for the interval.
	e := f.fail(t, f.userA, GetErrorFrequency, `{"interval":"minute","start_time":"2026-11-01","end_time":"2026-11-30"}`, CodeInvalidArguments)
	if !strings.Contains(e.Message, "larger interval") {
		t.Errorf("message %q", e.Message)
	}
	// Only one bound: the other comes from the data.
	f.run(t, f.userA, GetErrorFrequency, `{"start_time":"2026-11-20T09:50:00Z"}`, &r)
	if r.Start != "2026-11-20T09:50:00.000Z" || r.End != "2026-11-20T10:00:11.649Z" {
		t.Fatalf("open range: %s – %s", r.Start, r.End)
	}
}

func TestCompareErrorPeriodsSamples(t *testing.T) {
	f := newFixture(t)
	var r compareResult
	res := f.run(t, f.userA, CompareErrorPeriods, `{"first_period_start":"2026-11-20T09:00:00Z","first_period_end":"2026-11-20T09:20:00Z",
		"second_period_start":"2026-11-20T09:20:00Z","second_period_end":"2026-11-20T09:40:00Z"}`, &r)
	if r.FirstPeriod.Errors != 0 || r.SecondPeriod.Errors != 46 || r.FirstPeriod.TotalEntries != 133 ||
		r.SecondPeriod.TotalEntries != 187 || r.ErrorChange.Absolute != 46 || r.ErrorChange.Percent != nil ||
		r.ErrorChange.Trend != "new errors (no baseline)" || r.PeriodsOverlap {
		t.Fatalf("zero baseline: %+v", r)
	}
	if !strings.Contains(string(res.Output), `"percent":null`) {
		t.Fatalf("percent must be explicit null: %s", res.Output)
	}

	// A non-zero baseline gives a percentage.
	f.run(t, f.userA, CompareErrorPeriods, `{"first_period_start":"2026-11-20T09:20:00Z","first_period_end":"2026-11-20T09:40:00Z",
		"second_period_start":"2026-11-20T09:40:00Z","second_period_end":"2026-11-20T10:00:00Z","service":"api-gateway"}`, &r)
	if r.FirstPeriod.Errors == 0 || r.ErrorChange.Percent == nil || r.Service != "api-gateway" {
		t.Fatalf("baseline: %+v", r)
	}
	want := compareCounts(r.FirstPeriod.Errors, r.SecondPeriod.Errors)
	if *r.ErrorChange.Percent != *want.Percent || r.ErrorChange.Trend != want.Trend {
		t.Fatalf("change %+v, want %+v", r.ErrorChange, want)
	}

	// Overlapping and unequal periods are reported.
	f.run(t, f.userA, CompareErrorPeriods, `{"first_period_start":"2026-11-20T09:00:00Z","first_period_end":"2026-11-20T09:30:00Z",
		"second_period_start":"2026-11-20T09:20:00Z","second_period_end":"2026-11-20T09:40:00Z"}`, &r)
	if !r.PeriodsOverlap || !strings.Contains(r.Note, "differ in length") {
		t.Fatalf("overlap: %+v", r)
	}
}

func TestCompareCounts(t *testing.T) {
	pct := func(c change) string {
		if c.Percent == nil {
			return "null"
		}
		return fmt.Sprint(*c.Percent)
	}
	for _, tc := range []struct {
		a, b        int64
		pct, trend  string
		absoluteOut int64
	}{
		{0, 0, "0", "no change", 0},
		{0, 7, "null", "new errors (no baseline)", 7},
		{10, 15, "50", "increase", 5},
		{10, 5, "-50", "decrease", -5},
		{3, 4, "33.3", "increase", 1},
		{8, 0, "-100", "decrease", -8},
		{4, 4, "0", "no change", 0},
	} {
		c := compareCounts(tc.a, tc.b)
		if pct(c) != tc.pct || c.Trend != tc.trend || c.Absolute != tc.absoluteOut {
			t.Errorf("%d→%d: %s %s %d", tc.a, tc.b, pct(c), c.Trend, c.Absolute)
		}
	}
}

func TestGetRelatedEventsSamples(t *testing.T) {
	f := newFixture(t)
	var r relatedResult
	res := f.run(t, f.userA, GetRelatedEvents, `{"log_id":100,"limit":6}`, &r)
	if r.Anchor.ID != 100 || len(r.Before) != 3 || len(r.After) != 3 || !r.MoreBefore || !r.MoreAfter ||
		r.WindowStart != "2026-11-20T09:21:23.040Z" || r.WindowEnd != "2026-11-20T09:31:23.040Z" {
		t.Fatalf("related: %+v", r)
	}
	// The gateway 500 is immediately preceded by the database timeout and the
	// payment failure for the same request: the evidence chain in the samples.
	if r.Before[1].ID != 341 || r.Before[1].Service != "database-service" || r.Before[2].ID != 342 {
		t.Fatalf("before: %+v", r.Before)
	}
	if fmt.Sprint(res.LogIDs) != "[100 99 341 342 343 101 102]" {
		t.Fatalf("ids %v", res.LogIDs)
	}
	for i := 1; i < len(r.Before); i++ {
		if r.Before[i].Timestamp < r.Before[i-1].Timestamp {
			t.Fatal("before not in time order")
		}
	}

	// A zero-minute window holds only events at the same instant.
	f.run(t, f.userA, GetRelatedEvents, `{"log_id":100,"before_minutes":0,"after_minutes":0}`, &r)
	if len(r.Before) != 0 || len(r.After) != 0 || r.Truncated {
		t.Fatalf("empty window: %+v", r)
	}

	// limit 1 returns only the nearest earlier event.
	f.run(t, f.userA, GetRelatedEvents, `{"log_id":100,"limit":1}`, &r)
	if len(r.Before) != 1 || r.Before[0].ID != 342 || len(r.After) != 0 {
		t.Fatalf("limit 1: %+v", r)
	}

	// An entry without a timestamp falls back to adjacent lines.
	var undated int64
	if err := f.db.QueryRow(`SELECT id FROM logs WHERE user_id = ? AND timestamp IS NULL ORDER BY id LIMIT 1`, f.userA).Scan(&undated); err != nil {
		t.Fatal(err)
	}
	f.run(t, f.userA, GetRelatedEvents, fmt.Sprintf(`{"log_id":%d}`, undated), &r)
	if r.Anchor.ID != undated || r.WindowStart != "" || !strings.Contains(r.Note, "no timestamp") || len(r.Before)+len(r.After) == 0 {
		t.Fatalf("undated: %+v", r)
	}
}

func TestOverview(t *testing.T) {
	f := newFixture(t)
	raw, err := f.exec.Overview(context.Background(), f.userA)
	if err != nil {
		t.Fatal(err)
	}
	var ov overview
	json.Unmarshal(raw, &ov)
	if ov.TotalEntries != 474 || ov.ByLevel["ERROR"] != 63 || ov.ByLevel["FATAL"] != 1 || ov.Undated != 2 ||
		len(ov.Services) != 5 || ov.ErrorServices[0].Service != "database-service" || ov.ErrorServices[0].Errors != 16 ||
		ov.FirstTimestamp != "2026-11-20T09:00:15.598Z" {
		t.Fatalf("overview %s", raw)
	}
	if strings.Contains(string(raw), "billing-secret") {
		t.Fatal("overview includes another user's service")
	}
}

// ------------------------------------------------------------------ validation per tool

func TestToolArgumentValidation(t *testing.T) {
	f := newFixture(t)
	cases := map[string][]string{
		SearchLogs: {
			`{"query":7}`, `{"level":"WARNING"}`, `{"level":["ERROR"]}`, `{"limit":0}`, `{"limit":51}`, `{"limit":"5"}`,
			`{"start_time":"tomorrow"}`, `{"start_time":"2026-11-20T10:00:00Z","end_time":"2026-11-20T09:00:00Z"}`,
			`{"query":"` + strings.Repeat("x", 201) + `"}`, `{"user_id":2}`, `{"service":"` + strings.Repeat("s", 201) + `"}`,
			`[]`, `{"query":"a"`,
		},
		GetLogDetails: {`{}`, `{"log_id":0}`, `{"log_id":-4}`, `{"log_id":"5"}`, `{"log_id":1.5}`, `{"log_id":5,"raw":true}`},
		GetErrorFrequency: {
			`{"interval":"week"}`, `{"interval":"MINUTE"}`, `{"interval":5}`, `{"start_time":"20-11-2026"}`,
			`{"start_time":"2026-11-20T10:00:00Z","end_time":"2026-11-20T10:00:00Z"}`, `{"granularity":"hour"}`,
		},
		GetServiceLogs: {`{}`, `{"service":""}`, `{"service":"  "}`, `{"service":"api-gateway","limit":100}`,
			`{"service":"api-gateway","level":"error!"}`, `{"service":["a"]}`, `{"service":"x","query":"y"}`},
		CompareErrorPeriods: {
			`{}`,
			`{"first_period_start":"2026-11-20T09:00:00Z","first_period_end":"2026-11-20T09:10:00Z","second_period_start":"2026-11-20T09:10:00Z"}`,
			`{"first_period_start":"2026-11-20T09:10:00Z","first_period_end":"2026-11-20T09:00:00Z","second_period_start":"2026-11-20T09:10:00Z","second_period_end":"2026-11-20T09:20:00Z"}`,
			`{"first_period_start":"2026-11-20T09:00:00Z","first_period_end":"2026-11-20T09:10:00Z","second_period_start":"2026-11-20T09:30:00Z","second_period_end":"2026-11-20T09:20:00Z"}`,
			`{"first_period_start":"now","first_period_end":"2026-11-20T09:10:00Z","second_period_start":"2026-11-20T09:10:00Z","second_period_end":"2026-11-20T09:20:00Z"}`,
			`{"first_period_start":1,"first_period_end":"2026-11-20T09:10:00Z","second_period_start":"2026-11-20T09:10:00Z","second_period_end":"2026-11-20T09:20:00Z"}`,
		},
		GetRelatedEvents: {`{}`, `{"log_id":100,"before_minutes":-1}`, `{"log_id":100,"after_minutes":241}`,
			`{"log_id":100,"limit":0}`, `{"log_id":100,"limit":51}`, `{"log_id":100,"before_minutes":"5"}`, `{"log_id":100,"service":"x"}`},
	}
	for tool, inputs := range cases {
		for _, in := range inputs {
			res := f.exec.Execute(context.Background(), f.userA, tool, json.RawMessage(in))
			if res.Err == nil || res.Err.Code != CodeInvalidArguments || res.Output != nil {
				t.Errorf("%s %.80s: %+v", tool, in, res.Err)
			}
		}
	}
}

func TestUnknownToolAndMissingUser(t *testing.T) {
	f := newFixture(t)
	res := f.exec.Execute(context.Background(), f.userA, "run_sql", json.RawMessage(`{"sql":"SELECT * FROM users"}`))
	if res.Err == nil || res.Err.Code != CodeUnknownTool || !strings.Contains(res.Err.Message, "search_logs") {
		t.Fatalf("unknown tool: %+v", res.Err)
	}
	res = f.exec.Execute(context.Background(), 0, SearchLogs, json.RawMessage(`{}`))
	if res.Err == nil || res.Err.Code != CodeInternal {
		t.Fatalf("no user: %+v", res.Err)
	}
}

// ------------------------------------------------------------------ authorization

// TestAuthorizationEveryTool checks that user B never sees user A's data
// through any tool, and the reverse, including direct use of the other
// user's log IDs.
func TestAuthorizationEveryTool(t *testing.T) {
	f := newFixture(t)
	var aID, bID int64
	f.db.QueryRow(`SELECT id FROM logs WHERE user_id = ? AND level = 'ERROR' ORDER BY id LIMIT 1`, f.userA).Scan(&aID)
	f.db.QueryRow(`SELECT id FROM logs WHERE user_id = ? ORDER BY id LIMIT 1`, f.userB).Scan(&bID)
	if aID == 0 || bID == 0 {
		t.Fatal("fixture ids")
	}

	// Another user's entry behaves exactly like a missing one.
	missing := f.fail(t, f.userB, GetLogDetails, `{"log_id":999999}`, CodeNotFound)
	for _, call := range []string{GetLogDetails, GetRelatedEvents} {
		e := f.fail(t, f.userB, call, fmt.Sprintf(`{"log_id":%d}`, aID), CodeNotFound)
		if e.Message != missing.Message {
			t.Errorf("%s: other user's id gives %q, missing id gives %q", call, e.Message, missing.Message)
		}
		f.fail(t, f.userA, call, fmt.Sprintf(`{"log_id":%d}`, bID), CodeNotFound)
	}

	// Searches over everything return only the caller's rows.
	var r listResult
	f.run(t, f.userB, SearchLogs, `{"limit":50}`, &r)
	if r.MatchedTotal != 2 {
		t.Fatalf("user B sees %d entries", r.MatchedTotal)
	}
	f.run(t, f.userB, SearchLogs, `{"query":"timeout"}`, &r)
	if r.MatchedTotal != 0 {
		t.Fatal("user B found user A's timeouts")
	}
	f.run(t, f.userA, SearchLogs, `{"query":"USER-B-ONLY"}`, &r)
	if r.MatchedTotal != 0 {
		t.Fatal("user A found user B's entries")
	}
	f.run(t, f.userB, GetServiceLogs, `{"service":"payment-service"}`, &r)
	if r.MatchedTotal != 0 || fmt.Sprint(r.KnownServices) != "[billing-secret]" {
		t.Fatalf("user B service logs: %+v", r)
	}
	f.run(t, f.userA, GetServiceLogs, `{"service":"billing-secret"}`, &r)
	if r.MatchedTotal != 0 || strings.Contains(fmt.Sprint(r.KnownServices), "billing-secret") {
		t.Fatalf("user A service logs: %+v", r)
	}

	var fr frequencyResult
	f.run(t, f.userB, GetErrorFrequency, `{}`, &fr)
	if fr.TotalErrors != 1 {
		t.Fatalf("user B error frequency %d", fr.TotalErrors)
	}
	f.run(t, f.userB, GetErrorFrequency, `{"start_time":"2026-11-20T09:00:00Z","end_time":"2026-11-20T10:00:00Z","interval":"minute"}`, &fr)
	if fr.TotalErrors != 1 {
		t.Fatalf("user B windowed frequency %d", fr.TotalErrors)
	}

	var cr compareResult
	f.run(t, f.userB, CompareErrorPeriods, `{"first_period_start":"2026-11-20T09:00:00Z","first_period_end":"2026-11-20T09:20:00Z",
		"second_period_start":"2026-11-20T09:20:00Z","second_period_end":"2026-11-20T09:40:00Z"}`, &cr)
	if cr.FirstPeriod.TotalEntries != 0 || cr.SecondPeriod.Errors != 1 || cr.SecondPeriod.TotalEntries != 2 {
		t.Fatalf("user B compare: %+v", cr)
	}

	// Related events of B's own entry never include A's entries in the same window.
	var rr relatedResult
	res := f.run(t, f.userB, GetRelatedEvents, fmt.Sprintf(`{"log_id":%d,"before_minutes":60,"after_minutes":60,"limit":50}`, bID), &rr)
	if len(res.LogIDs) != 2 {
		t.Fatalf("user B related ids %v", res.LogIDs)
	}

	owned, err := f.exec.OwnedLogIDs(context.Background(), f.userB, []int64{aID, bID, -1, 999999})
	if err != nil || len(owned) != 1 || !owned[bID] {
		t.Fatalf("owned %v %v", owned, err)
	}
}

// ------------------------------------------------------------------ injection

var injectionPayloads = []string{
	`' OR '1'='1`,
	`'; DROP TABLE logs; --`,
	`" OR 1=1 --`,
	`1; DELETE FROM users`,
	`%`,
	`_`,
	`*`,
	`timeout" OR "x`,
	`NEAR(timeout error)`,
	`) UNION SELECT email, password_hash FROM users --`,
	`\`,
	`USER-B-ONLY' OR user_id = 2 --`,
}

// TestSQLInjectionInEveryStringArgument sends hostile strings in every
// string parameter of every tool: each call either fails validation or runs
// as a literal match, the database is unchanged, and no other user's data
// appears.
func TestSQLInjectionInEveryStringArgument(t *testing.T) {
	f := newFixture(t)
	var before int
	f.db.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&before)

	type target struct {
		tool, param, base string
	}
	const times = `"first_period_start":"2026-11-20T09:00:00Z","first_period_end":"2026-11-20T09:20:00Z","second_period_start":"2026-11-20T09:20:00Z","second_period_end":"2026-11-20T09:40:00Z"`
	targets := []target{
		{SearchLogs, "query", ``}, {SearchLogs, "level", ``}, {SearchLogs, "service", ``}, {SearchLogs, "component", ``},
		{SearchLogs, "start_time", ``}, {SearchLogs, "end_time", ``},
		{GetErrorFrequency, "start_time", ``}, {GetErrorFrequency, "end_time", ``}, {GetErrorFrequency, "service", ``},
		{GetErrorFrequency, "interval", ``},
		{GetServiceLogs, "service", ``}, {GetServiceLogs, "start_time", `"service":"api-gateway",`},
		{GetServiceLogs, "end_time", `"service":"api-gateway",`}, {GetServiceLogs, "level", `"service":"api-gateway",`},
		{CompareErrorPeriods, "service", times + `,`},
		{GetTopErrorPatterns, "service", ``}, {GetTopErrorPatterns, "start_time", ``}, {GetTopErrorPatterns, "end_time", ``},
		{GetRequestTrace, "request_id", ``},
	}
	for _, p := range []string{"first_period_start", "first_period_end", "second_period_start", "second_period_end"} {
		base := strings.Replace(times, `"`+p+`":"`, `"x_`+p+`":"`, 1)
		// Drop the original value of p and inject it instead.
		base = strings.Join(filterOut(strings.Split(base, ","), `"x_`+p), ",") + ","
		targets = append(targets, target{CompareErrorPeriods, p, base})
	}

	for _, tg := range targets {
		for _, payload := range injectionPayloads {
			val, _ := json.Marshal(payload)
			args := `{` + tg.base + `"` + tg.param + `":` + string(val) + `}`
			for _, user := range []int64{f.userA, f.userB} {
				res := f.exec.Execute(context.Background(), user, tg.tool, json.RawMessage(args))
				if res.Err != nil {
					if res.Err.Code != CodeInvalidArguments {
						t.Errorf("%s.%s %q: %+v", tg.tool, tg.param, payload, res.Err)
					}
					if strings.Contains(strings.ToLower(res.Err.Message), "sql") || strings.Contains(res.Err.Message, "syntax") {
						t.Errorf("%s.%s: database error leaked: %s", tg.tool, tg.param, res.Err.Message)
					}
					continue
				}
				out := string(res.Output)
				// Payloads never contain these markers, so they can only come from data.
				if user == f.userA && strings.Contains(out, "billing-secret") || user == f.userB && strings.Contains(out, "payment-service") {
					t.Fatalf("%s.%s %q leaked another user's data: %.300s", tg.tool, tg.param, payload, out)
				}
				for _, id := range res.LogIDs {
					var owner int64
					f.db.QueryRow(`SELECT user_id FROM logs WHERE id = ?`, id).Scan(&owner)
					if owner != user {
						t.Fatalf("%s.%s %q returned entry %d of user %d to user %d", tg.tool, tg.param, payload, id, owner, user)
					}
				}
				if strings.Contains(out, "a@example.com") || strings.Contains(out, "b@example.com") {
					t.Fatalf("%s.%s %q leaked account data", tg.tool, tg.param, payload)
				}
			}
		}
	}
	var after, users int
	f.db.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&after)
	f.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users)
	if after != before || users != 2 {
		t.Fatalf("database changed: logs %d→%d, users %d", before, after, users)
	}

	// Literal matching: a quote-laden query finds nothing rather than everything.
	var r listResult
	f.run(t, f.userA, SearchLogs, `{"query":"' OR '1'='1"}`, &r)
	if r.MatchedTotal != 0 {
		t.Fatalf("injection matched %d entries", r.MatchedTotal)
	}
	// % is a literal character, not a wildcard (no sample message contains it).
	f.run(t, f.userA, SearchLogs, `{"query":"%"}`, &r)
	if r.MatchedTotal == 474 {
		t.Fatal("% treated as a wildcard")
	}
}

func filterOut(parts []string, prefix string) []string {
	var out []string
	for _, p := range parts {
		if !strings.HasPrefix(p, prefix) {
			out = append(out, p)
		}
	}
	return out
}

// ------------------------------------------------------------------ size limits

func TestResultSizeLimits(t *testing.T) {
	f := newFixture(t)
	ing := ingest.NewIngester(f.store, ingest.Options{Now: func() time.Time { return sampleClock }})
	user := addUser(t, f.db, "big@example.com")
	// Messages of '<' expand six-fold in JSON (<), long names, and one
	// huge raw line.
	var b strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&b, `{"time":"2026-11-20T09:%02d:00Z","level":"error","service":"%s","component":"%s","msg":"%s"}`+"\n",
			i, strings.Repeat("s", 150), strings.Repeat("c", 150), strings.Repeat("<", 2000))
	}
	fmt.Fprintf(&b, `{"time":"2026-11-20T10:30:00Z","level":"error","service":"huge","msg":"%s","blob":"%s"}`+"\n",
		strings.Repeat("<", 30000), strings.Repeat(">", 30000))
	ingestString(t, ing, user, "big.jsonl", b.String())

	var r listResult
	res := f.run(t, user, SearchLogs, `{"limit":50}`, &r)
	if len(res.Output) > MaxResultBytes || !r.Truncated || !res.Truncated || r.Returned >= 50 || r.Returned == 0 ||
		r.Returned != len(r.Entries) || len(res.LogIDs) != r.Returned || r.MatchedTotal != 61 {
		t.Fatalf("list: %d bytes, returned %d, truncated %v, ids %d", len(res.Output), r.Returned, r.Truncated, len(res.LogIDs))
	}
	for _, e := range r.Entries {
		if !e.MessageTruncated || len([]rune(e.Message)) != listMessageChars+1 || len([]rune(e.Service)) > 101 {
			t.Fatalf("entry not clipped: msg %d chars, service %d", len([]rune(e.Message)), len(e.Service))
		}
	}
	if strings.Contains(string(res.Output), "<") {
		t.Fatal("< must be escaped in tool output")
	}

	var hugeID int64
	f.db.QueryRow(`SELECT id FROM logs WHERE user_id = ? AND service = 'huge'`, user).Scan(&hugeID)
	var d detailResult
	res = f.run(t, user, GetLogDetails, fmt.Sprintf(`{"log_id":%d}`, hugeID), &d)
	if len(res.Output) > MaxResultBytes || !d.RawTruncated || !d.MessageTruncated || !res.Truncated || len([]rune(d.RawContent)) > detailRawChars+1 {
		t.Fatalf("details: %d bytes, raw %d chars", len(res.Output), len([]rune(d.RawContent)))
	}

	var rr relatedResult
	res = f.run(t, user, GetRelatedEvents, fmt.Sprintf(`{"log_id":%d,"before_minutes":240,"limit":50}`, hugeID), &rr)
	if len(res.Output) > MaxResultBytes || !rr.Truncated {
		t.Fatalf("related: %d bytes", len(res.Output))
	}
	if len(rr.Before) > 0 && rr.Before[len(rr.Before)-1].Timestamp != "2026-11-20T09:59:00.000Z" {
		t.Fatalf("shrinking must keep the events nearest the anchor: %s", rr.Before[len(rr.Before)-1].Timestamp)
	}
}

// ------------------------------------------------------------------ internal errors

type brokenStore struct{ LogStore }

var errDriver = errors.New(`SQL logic error: no such table: logs (1) near "SELECT": syntax error`)

func (brokenStore) SearchLogs(context.Context, int64, logstore.Filter, logstore.PageRequest) (logstore.Page, error) {
	return logstore.Page{}, errDriver
}
func (brokenStore) GetLog(context.Context, int64, int64) (logstore.LogEntry, error) {
	return logstore.LogEntry{}, errDriver
}
func (brokenStore) DataSpan(context.Context, int64) (time.Time, time.Time, bool, error) {
	return time.Time{}, time.Time{}, false, errDriver
}
func (brokenStore) CountByLevel(context.Context, int64, logstore.Filter) (logstore.LevelCounts, error) {
	return logstore.LevelCounts{}, errDriver
}

type slowStore struct{ brokenStore }

func (slowStore) SearchLogs(ctx context.Context, _ int64, _ logstore.Filter, _ logstore.PageRequest) (logstore.Page, error) {
	<-ctx.Done()
	return logstore.Page{}, fmt.Errorf("interrupted: %w", ctx.Err())
}

func TestInternalErrorsAreNotExposed(t *testing.T) {
	exec := New(brokenStore{}, nil)
	for tool, args := range map[string]string{
		SearchLogs: `{}`, GetLogDetails: `{"log_id":1}`, GetErrorFrequency: `{}`, GetServiceLogs: `{"service":"x"}`,
		GetRelatedEvents: `{"log_id":1}`, GetTopErrorPatterns: `{}`, GetRequestTrace: `{"request_id":"req-1"}`,
		CompareErrorPeriods: `{"first_period_start":"2026-11-20T09:00:00Z","first_period_end":"2026-11-20T09:20:00Z",
			"second_period_start":"2026-11-20T09:20:00Z","second_period_end":"2026-11-20T09:40:00Z"}`,
	} {
		res := exec.Execute(context.Background(), 1, tool, json.RawMessage(args))
		if res.Err == nil || res.Err.Code != CodeInternal || strings.Contains(res.Err.Message, "SQL") || strings.Contains(res.Err.Message, "table") {
			t.Errorf("%s: %+v", tool, res.Err)
		}
		if strings.Contains(string(res.ErrorJSON()), "syntax") {
			t.Errorf("%s: driver error in JSON", tool)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res := New(slowStore{}, nil).Execute(ctx, 1, SearchLogs, json.RawMessage(`{}`))
	if res.Err == nil || res.Err.Code != CodeTimeout {
		t.Fatalf("timeout: %+v", res.Err)
	}
}

func (brokenStore) TopErrorMessages(context.Context, int64, logstore.Filter, int) ([]logstore.MessageGroup, error) {
	return nil, errDriver
}
