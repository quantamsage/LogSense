package investigation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"logsense/internal/ai"
	"logsense/internal/ingest"
	"logsense/internal/logstore"
	"logsense/internal/tools"
)

// Scenario tests: each builds deterministic logs for one troubleshooting
// situation, then drives the real engine, tools and SQLite store with a
// scripted model that makes the tool calls an investigator would make and
// writes an answer from what the tools returned. They prove that the tools
// surface the evidence each scenario needs and that the server-side checks
// accept grounded answers and flag ungrounded ones. The model is scripted:
// these tests say nothing about how well a live model reasons.

type scenario struct {
	t     *testing.T
	store *logstore.Store
	exec  *tools.Executor
	sql   *SQLStore
	user  int64
}

func newScenario(t *testing.T, logs string) *scenario {
	t.Helper()
	db := openDB(t)
	s := &scenario{t: t, store: logstore.New(db), sql: NewSQLStore(db)}
	s.user = addUser(t, db, "ops@example.com")
	other := addUser(t, db, "other@example.com")
	ing := ingest.NewIngester(s.store, ingest.Options{Now: func() time.Time { return sampleClock }})
	if _, err := ing.Ingest(context.Background(), s.user, "app.jsonl", strings.NewReader(logs)); err != nil {
		t.Fatal(err)
	}
	// Another user's failures must never show up in this user's evidence.
	if _, err := ing.Ingest(context.Background(), other, "other.jsonl", strings.NewReader(
		logLine("2026-11-20T09:25:00Z", "error", "database-service", "OTHER-USER connection refused"))); err != nil {
		t.Fatal(err)
	}
	s.exec = tools.New(s.store, nil)
	return s
}

func logLine(ts, level, service, msg string) string {
	b, _ := json.Marshal(map[string]string{"time": ts, "level": level, "service": service, "msg": msg})
	return string(b) + "\n"
}

// at returns 2026-11-20 at h:m:s UTC in ISO form.
func at(h, m, s int) string {
	return time.Date(2026, 11, 20, h, m, s, 0, time.UTC).Format(time.RFC3339)
}

// background writes healthy INFO traffic for several services, one entry per
// service every two minutes from 08:30 to 10:00.
func background(services ...string) string {
	var b strings.Builder
	for m := 0; m < 90; m += 2 {
		for i, svc := range services {
			b.WriteString(logLine(at(8, 30+m, 5+i), "info", svc, fmt.Sprintf("request handled status=200 duration_ms=%d", 20+m%7)))
		}
	}
	return b.String()
}

// result decodes the JSON inside a wrapped tool result.
func result(t *testing.T, b ai.Block) map[string]any {
	t.Helper()
	if b.IsError {
		t.Fatalf("tool error: %s", b.Content)
	}
	start, end := strings.Index(b.Content, "\n{"), strings.LastIndex(b.Content, "}")
	var m map[string]any
	if start < 0 || json.Unmarshal([]byte(b.Content[start+1:end+1]), &m) != nil {
		t.Fatalf("result not JSON: %.200s", b.Content)
	}
	return m
}

func entries(m map[string]any, key string) []map[string]any {
	list, _ := m[key].([]any)
	var out []map[string]any
	for _, x := range list {
		if e, ok := x.(map[string]any); ok {
			out = append(out, e)
		}
	}
	return out
}

func idOf(e map[string]any) string { return fmt.Sprint(int64(e["id"].(float64))) }

func numOf(m map[string]any, k string) int64 {
	f, _ := m[k].(float64)
	return int64(f)
}

// investigate runs a stored investigation with the script and returns the
// outcome and the recorded trace.
func (s *scenario) investigate(question string, steps ...func(ai.Request) (ai.Response, error)) (Outcome, []ToolCall) {
	s.t.Helper()
	ctx := context.Background()
	engine := NewEngine(&scripted{steps: steps}, s.exec, EngineConfig{MaxToolCalls: 8})
	id, turnID, err := s.sql.Create(ctx, s.user, question, engine.ModelName(), sampleClock)
	if err != nil {
		s.t.Fatal(err)
	}
	o := engine.RunTurn(ctx, TurnInput{UserID: s.user, InvestigationID: id, TurnID: turnID, Question: question}, s.sql)
	if err := s.sql.Finish(ctx, id, turnID, o, sampleClock); err != nil {
		s.t.Fatal(err)
	}
	calls, err := s.sql.ToolCalls(ctx, s.user, id)
	if err != nil {
		s.t.Fatal(err)
	}
	return o, calls
}

// assertGrounded checks the common expectations of a grounded investigation.
func assertGrounded(t *testing.T, o Outcome, calls []ToolCall, wantTools ...string) {
	t.Helper()
	if o.Status != StatusCompleted {
		t.Fatalf("status %s: %s", o.Status, o.Error)
	}
	if len(calls) != len(wantTools) {
		t.Fatalf("trace has %d calls, want %v", len(calls), wantTools)
	}
	for i, c := range calls {
		if c.ToolName != wantTools[i] || c.Error != "" || c.Result == "" || c.TurnID == 0 {
			t.Fatalf("call %d: %+v", i, c)
		}
	}
	if len(o.Meta.Citations) == 0 || len(o.Meta.Flagged()) != 0 {
		t.Fatalf("citations %+v", o.Meta.Citations)
	}
	if len(o.Meta.Claims) != 0 || len(o.Meta.MissingSections) != 0 || len(o.Meta.EvidenceLevels) == 0 {
		t.Fatalf("checks: claims %+v missing %v levels %v", o.Meta.Claims, o.Meta.MissingSections, o.Meta.EvidenceLevels)
	}
	if strings.Contains(strings.Join(o.Meta.Warnings, " "), "OTHER-USER") {
		t.Fatal("another user's data")
	}
	for _, c := range calls {
		if strings.Contains(c.Result, "OTHER-USER") {
			t.Fatal("another user's data in the trace")
		}
	}
}

// Scenario 1: one service with repeated database errors.
func TestScenarioRepeatedDatabaseErrors(t *testing.T) {
	logs := background("api-gateway", "order-service", "database-service")
	for i := 0; i < 12; i++ {
		logs += logLine(at(9, 10+i, 30), "error", "order-service", fmt.Sprintf("db query failed: connection refused to db-primary:5432 attempt=%d", i+1))
	}
	s := newScenario(t, logs)
	var firstID, latestID string
	o, calls := s.investigate("Why does order-service keep failing?",
		toolUse("get_top_error_patterns", `{}`),
		func(req ai.Request) (ai.Response, error) {
			r := result(t, lastToolResults(req)[0])
			pats := entries(r, "patterns")
			// The recurring failure is detected as one pattern, in one service.
			if numOf(r, "total_errors") != 12 || len(pats) != 1 || numOf(pats[0], "count") != 12 ||
				fmt.Sprint(pats[0]["services"]) != "[order-service]" || pats[0]["share_percent"].(float64) != 100 ||
				!strings.Contains(pats[0]["pattern"].(string), "connection refused to db-primary:<n> attempt=<n>") {
				t.Fatalf("patterns %v", r)
			}
			latestID = idOf(pats[0]["latest_example"].(map[string]any))
			return toolUse("get_error_frequency", `{"service":"order-service","interval":"minute","start_time":"2026-11-20T09:00:00Z","end_time":"2026-11-20T09:30:00Z"}`,
				"search_logs", `{"service":"order-service","level":"ERROR","limit":50}`)(req)
		},
		func(req ai.Request) (ai.Response, error) {
			res := lastToolResults(req)
			freq, search := result(t, res[0]), result(t, res[1])
			// One error per minute, from 09:10 to 09:21.
			if numOf(freq, "total_errors") != 12 || numOf(freq["peak"].(map[string]any), "count") != 1 {
				t.Fatalf("frequency %v", freq)
			}
			list := entries(search, "entries")
			if numOf(search, "matched_total") != 12 || len(list) != 12 || list[11]["timestamp"] != "2026-11-20T09:10:30.000Z" {
				t.Fatalf("search %v", search)
			}
			firstID = idOf(list[11])
			return answer(fmt.Sprintf(`## Summary
[Confirmed] order-service failed 12 times between 09:10 and 09:21 because it could not connect to its database host db-primary [log:%[1]s] [log:%[2]s].

## Observations
- [Confirmed] All 12 errors share one pattern, "connection refused to db-primary", and come from order-service [log:%[1]s].
- [Confirmed] The first failure was at 2026-11-20 09:10 [log:%[1]s] and the latest at 2026-11-20 09:21 [log:%[2]s].
- [Strongly supported] No other service logged errors in this period, so the problem is specific to this connection.

## Evidence
- [log:%[1]s] 09:10:30 order-service: connection refused to db-primary:5432.
- [log:%[2]s] 09:21:30 order-service: the same error on attempt 12.

## Likely root cause
[Strongly supported] The database at db-primary:5432 was unreachable from order-service for about 12 minutes. [Possible] The database was down or a network rule blocked the port; the logs do not show which.

## Confidence
Medium - the failure is clear, but nothing in the logs says why the database refused connections.

## Recommended actions
1. Check db-primary's health and restarts around 09:10 UTC.
2. Verify network and firewall rules between order-service and port 5432.`, firstID, latestID))(req)
		},
	)
	assertGrounded(t, o, calls, "get_top_error_patterns", "get_error_frequency", "search_logs")
}

// Scenario 2: a sudden increase in HTTP 500 responses.
func TestScenarioSuddenHTTP500Increase(t *testing.T) {
	logs := background("api-gateway", "checkout-service")
	logs += logLine(at(9, 5, 0), "error", "api-gateway", "POST /api/checkout 500 upstream timeout")
	logs += logLine(at(9, 20, 0), "error", "api-gateway", "POST /api/checkout 500 upstream timeout")
	for i := 0; i < 25; i++ {
		logs += logLine(at(9, 40, i*20), "error", "api-gateway", "POST /api/checkout 500 upstream timeout")
	}
	s := newScenario(t, logs)
	var baselineID, spikeFirstID string
	o, calls := s.investigate("Why are there so many HTTP 500 errors?",
		toolUse("compare_error_periods", `{"first_period_start":"2026-11-20T09:00:00Z","first_period_end":"2026-11-20T09:30:00Z","second_period_start":"2026-11-20T09:30:00Z","second_period_end":"2026-11-20T10:00:00Z","service":"api-gateway"}`,
			"get_error_frequency", `{"service":"api-gateway","interval":"minute","start_time":"2026-11-20T09:00:00Z","end_time":"2026-11-20T10:00:00Z"}`),
		func(req ai.Request) (ai.Response, error) {
			res := lastToolResults(req)
			cmp, freq := result(t, res[0]), result(t, res[1])
			first, second := cmp["first_period"].(map[string]any), cmp["second_period"].(map[string]any)
			ch := cmp["error_change"].(map[string]any)
			// The spike is detected: 2 -> 25 errors, +1150 %.
			if numOf(first, "errors") != 2 || numOf(second, "errors") != 25 || ch["trend"] != "increase" || ch["percent"].(float64) != 1150 {
				t.Fatalf("compare %v", cmp)
			}
			peak := freq["peak"].(map[string]any)
			if numOf(freq, "total_errors") != 27 || peak["start"] != "2026-11-20T09:40:00.000Z" || numOf(peak, "count") != 3 {
				t.Fatalf("frequency %v", freq)
			}
			return toolUse("search_logs", `{"query":"checkout 500","level":"ERROR","start_time":"2026-11-20T09:00:00Z","end_time":"2026-11-20T09:30:00Z"}`,
				"search_logs", `{"query":"checkout 500","level":"ERROR","start_time":"2026-11-20T09:30:00Z","end_time":"2026-11-20T10:00:00Z","limit":50}`)(req)
		},
		func(req ai.Request) (ai.Response, error) {
			res := lastToolResults(req)
			base, spike := entries(result(t, res[0]), "entries"), entries(result(t, res[1]), "entries")
			if len(base) != 2 || len(spike) != 25 {
				t.Fatalf("baseline %d, spike %d", len(base), len(spike))
			}
			baselineID, spikeFirstID = idOf(base[0]), idOf(spike[len(spike)-1])
			return answer(fmt.Sprintf(`## Summary
[Confirmed] api-gateway's HTTP 500 errors jumped from 2 in 09:00-09:30 to 25 in 09:30-10:00, all on POST /api/checkout with "upstream timeout" [log:%[1]s] [log:%[2]s].

## Observations
- [Confirmed] compare_error_periods shows 2 errors before and 25 errors after 09:30, an increase of 1150%% [log:%[2]s].
- [Confirmed] The burst starts at 2026-11-20 09:40 and peaks at 3 errors per minute [log:%[2]s].
- [Confirmed] Before the burst, the same error occurred occasionally [log:%[1]s].

## Evidence
- [log:%[1]s] 09:20 api-gateway: POST /api/checkout 500 upstream timeout (baseline).
- [log:%[2]s] 09:40:00 api-gateway: first error of the burst.

## Likely root cause
[Strongly supported] The upstream behind /api/checkout stopped answering in time from 09:40, so the gateway returned 500s. [Insufficiently supported] The upstream's own logs show no errors, so why it slowed down is not visible here.

## Confidence
Medium - the spike and its endpoint are certain; the upstream cause is not in the logs.

## Recommended actions
1. Check checkout-service latency and resource use from 09:40 UTC.
2. Review the gateway's upstream timeout for /api/checkout.`, baselineID, spikeFirstID))(req)
		},
	)
	assertGrounded(t, o, calls, "compare_error_periods", "get_error_frequency", "search_logs", "search_logs")
}

// Scenario 3: a service with authentication failures.
func TestScenarioAuthenticationFailures(t *testing.T) {
	logs := background("auth-service", "api-gateway")
	logs += logLine(at(9, 14, 50), "warn", "auth-service", "signing key rotated: active kid=k2, kid=k1 removed")
	for i := 0; i < 15; i++ {
		logs += logLine(at(9, 15, i*30), "error", "auth-service", fmt.Sprintf("login failed: invalid token signature kid=k1 user=user%d", 40+i))
	}
	s := newScenario(t, logs)
	var rotationID, firstFailID string
	o, calls := s.investigate("Why are users unable to log in?",
		toolUse("search_logs", `{"query":"login failed","service":"auth-service","limit":50}`,
			"get_top_error_patterns", `{"service":"auth-service"}`),
		func(req ai.Request) (ai.Response, error) {
			res := lastToolResults(req)
			search, pats := result(t, res[0]), result(t, res[1])
			list := entries(search, "entries")
			if numOf(search, "matched_total") != 15 || len(list) != 15 {
				t.Fatalf("search %v", search)
			}
			p := entries(pats, "patterns")
			if len(p) != 1 || numOf(p[0], "count") != 15 || !strings.Contains(p[0]["pattern"].(string), "invalid token signature kid=k<n>") {
				t.Fatalf("patterns %v", pats)
			}
			firstFailID = idOf(list[len(list)-1])
			return toolUse("get_related_events", `{"log_id":`+firstFailID+`,"before_minutes":2,"after_minutes":0,"limit":10}`)(req)
		},
		func(req ai.Request) (ai.Response, error) {
			rel := result(t, lastToolResults(req)[0])
			before := entries(rel, "before")
			// The key rotation is found right before the first failure.
			last := before[len(before)-1]
			if !strings.Contains(last["message"].(string), "signing key rotated") || last["level"] != "WARN" || last["service"] != "auth-service" {
				t.Fatalf("before %v", before)
			}
			rotationID = idOf(last)
			return answer(fmt.Sprintf(`## Summary
[Strongly supported] Logins fail since 09:15 because tokens are still signed with key k1, which auth-service removed when it rotated its signing key 10 seconds before the first failure [log:%[1]s] [log:%[2]s].

## Observations
- [Confirmed] auth-service logged 15 "login failed: invalid token signature kid=k1" errors from 09:15 [log:%[2]s].
- [Confirmed] At 2026-11-20 09:14 auth-service rotated its signing key and removed kid=k1 [log:%[1]s].

## Evidence
- [log:%[1]s] 09:14:50 auth-service WARN: signing key rotated, kid=k1 removed.
- [log:%[2]s] 09:15:00 auth-service ERROR: first invalid token signature for kid=k1.

## Likely root cause
[Strongly supported] The rotation removed k1 while clients still held tokens signed with it, so every such login fails.

## Confidence
High - the rotation and the failures are directly linked by the kid in the messages.

## Recommended actions
1. Restore k1 as a verification-only key until old tokens expire.
2. Rotate keys with an overlap period in future.`, rotationID, firstFailID))(req)
		},
	)
	assertGrounded(t, o, calls, "search_logs", "get_top_error_patterns", "get_related_events")
	if o.Meta.Confidence != "high" {
		t.Fatalf("confidence %q", o.Meta.Confidence)
	}
}

// Scenario 4: errors preceded by warning messages.
func TestScenarioErrorsPrecededByWarnings(t *testing.T) {
	logs := background("payment-service", "api-gateway")
	logs += logLine(at(9, 20, 0), "warn", "payment-service", "connection pool usage 85% (17/20)")
	logs += logLine(at(9, 22, 0), "warn", "payment-service", "connection pool usage 95% (19/20)")
	logs += logLine(at(9, 23, 0), "warn", "payment-service", "slow query 2300ms table=charges")
	for i := 0; i < 10; i++ {
		logs += logLine(at(9, 24, i*15), "error", "payment-service", "connection pool exhausted: timeout waiting for connection")
	}
	s := newScenario(t, logs)
	var firstErr time.Time
	var firstErrID string
	var warnIDs []string
	o, calls := s.investigate("What happened before the payment errors started?",
		toolUse("search_logs", `{"service":"payment-service","level":"ERROR","limit":50}`),
		func(req ai.Request) (ai.Response, error) {
			list := entries(result(t, lastToolResults(req)[0]), "entries")
			oldest := list[len(list)-1]
			firstErrID = idOf(oldest)
			firstErr, _ = time.Parse(time.RFC3339, oldest["timestamp"].(string))
			return toolUse("get_related_events", `{"log_id":`+firstErrID+`,"before_minutes":5,"after_minutes":1,"limit":20}`,
				"get_service_logs", `{"service":"payment-service","level":"WARN"}`)(req)
		},
		func(req ai.Request) (ai.Response, error) {
			res := lastToolResults(req)
			rel, warns := result(t, res[0]), result(t, res[1])
			// Every warning lies within 5 minutes before the first error.
			for _, e := range entries(rel, "before") {
				if e["level"] != "WARN" {
					continue
				}
				ts, _ := time.Parse(time.RFC3339, e["timestamp"].(string))
				if !ts.Before(firstErr) || firstErr.Sub(ts) > 5*time.Minute {
					t.Fatalf("warning outside the window: %v", e)
				}
				warnIDs = append(warnIDs, idOf(e))
			}
			if len(warnIDs) != 3 || numOf(warns, "matched_total") != 3 {
				t.Fatalf("warnings before the first error: %v (service WARNs %d)", warnIDs, numOf(warns, "matched_total"))
			}
			return answer(fmt.Sprintf(`## Summary
[Strongly supported] payment-service ran out of database connections at 09:24; its pool had been filling up for four minutes, with a slow query just before [log:%[1]s] [log:%[2]s] [log:%[4]s].

## Observations
- [Confirmed] Pool usage warnings at 09:20 (85%%) and 09:22 (95%%) [log:%[1]s] [log:%[2]s].
- [Confirmed] A slow query of 2300ms on table charges at 09:23 [log:%[3]s].
- [Confirmed] From 2026-11-20 09:24 the service logged "connection pool exhausted" errors [log:%[4]s].

## Evidence
- [log:%[1]s] 09:20 WARN pool 85%%.
- [log:%[2]s] 09:22 WARN pool 95%%.
- [log:%[3]s] 09:23 WARN slow query.
- [log:%[4]s] 09:24 ERROR pool exhausted.

## Likely root cause
[Strongly supported] Slow queries held connections longer, the pool saturated and requests timed out waiting for a connection. [Possible] A traffic increase contributed; the logs show no change in request volume.

## Confidence
Medium - the warning sequence is clear; what made queries slow is not in the logs.

## Recommended actions
1. Inspect the slow query on table charges and its execution plan.
2. Alert on pool usage above 80%% and review the pool size.`, warnIDs[0], warnIDs[1], warnIDs[2], firstErrID))(req)
		},
	)
	assertGrounded(t, o, calls, "search_logs", "get_related_events", "get_service_logs")
}

// Scenario 5: two services experiencing related failures.
func TestScenarioRelatedFailuresAcrossServices(t *testing.T) {
	logs := background("payment-service", "database-service", "api-gateway")
	for n := 0; n < 6; n++ {
		req := fmt.Sprintf("req-50%d", n)
		logs += logLine(at(9, 30+n, 0), "error", "database-service", "deadlock detected on table payments request_id="+req)
		logs += logLine(at(9, 30+n, 1), "error", "payment-service", "charge failed: upstream database error request_id="+req)
	}
	s := newScenario(t, logs)
	reqID := func(msg string) string { return msg[strings.Index(msg, "request_id=")+len("request_id="):] }
	var payIDs, dbIDs []string
	o, calls := s.investigate("Are the payment failures related to the database errors?",
		toolUse("search_logs", `{"service":"payment-service","level":"ERROR"}`, "search_logs", `{"service":"database-service","level":"ERROR"}`),
		func(req ai.Request) (ai.Response, error) {
			res := lastToolResults(req)
			pay, db := entries(result(t, res[0]), "entries"), entries(result(t, res[1]), "entries")
			// Every payment failure has a database error with the same request ID.
			dbReqs := map[string]bool{}
			for _, e := range db {
				dbReqs[reqID(e["message"].(string))] = true
			}
			if len(pay) != 6 || len(db) != 6 {
				t.Fatalf("pay %d db %d", len(pay), len(db))
			}
			for _, e := range pay {
				if !dbReqs[reqID(e["message"].(string))] {
					t.Fatalf("uncorrelated payment failure %v", e)
				}
			}
			return toolUse("get_request_trace", `{"request_id":"`+reqID(pay[0]["message"].(string))+`"}`,
				"get_request_trace", `{"request_id":"`+reqID(pay[5]["message"].(string))+`"}`)(req)
		},
		func(req ai.Request) (ai.Response, error) {
			for _, b := range lastToolResults(req) {
				tr := result(t, b)
				svcs := entries(tr, "services")
				list := entries(tr, "entries")
				// The database error comes first, then the payment failure.
				if len(svcs) != 2 || svcs[0]["service"] != "database-service" || svcs[1]["service"] != "payment-service" || len(list) != 2 {
					t.Fatalf("trace %v", tr)
				}
				dbIDs = append(dbIDs, idOf(list[0]))
				payIDs = append(payIDs, idOf(list[1]))
			}
			return answer(fmt.Sprintf(`## Summary
[Strongly supported] The payment failures are caused by database deadlocks: each failed charge follows a deadlock on table payments for the same request one second earlier [log:%[1]s] [log:%[2]s].

## Observations
- [Confirmed] payment-service and database-service each logged 6 errors between 09:30 and 09:35 [log:%[2]s] [log:%[4]s].
- [Confirmed] Every payment error shares its request ID with a database deadlock (e.g. the first request) [log:%[1]s] [log:%[2]s].
- [Confirmed] In each traced request the deadlock comes first [log:%[3]s] [log:%[4]s].

## Evidence
- [log:%[1]s] database-service: deadlock detected on table payments.
- [log:%[2]s] payment-service: charge failed, upstream database error, same request.
- [log:%[3]s] [log:%[4]s] the same sequence for the last request.

## Likely root cause
[Strongly supported] Concurrent writes to table payments deadlock, and payment-service surfaces each deadlock as a failed charge. [Possible] A recent change in transaction ordering introduced the deadlocks.

## Confidence
High - request IDs link every payment failure to a preceding deadlock.

## Recommended actions
1. Review the transactions that write to table payments for inconsistent lock ordering.
2. Retry deadlocked transactions in payment-service.`, dbIDs[1], payIDs[1], dbIDs[0], payIDs[0]))(req)
		},
	)
	assertGrounded(t, o, calls, "search_logs", "search_logs", "get_request_trace", "get_request_trace")
}

// Scenario 6: insufficient data to determine a root cause. A confident
// answer without evidence is flagged; an honest one passes.
func TestScenarioInsufficientData(t *testing.T) {
	logs := background("web-app")
	logs += logLine(at(9, 31, 0), "error", "web-app", "unexpected error occurred")
	s := newScenario(t, logs)

	script := func(final func(errID string) string) []func(ai.Request) (ai.Response, error) {
		var errID string
		return []func(ai.Request) (ai.Response, error){
			toolUse("get_error_frequency", `{"interval":"hour"}`, "search_logs", `{"level":"ERROR"}`),
			func(req ai.Request) (ai.Response, error) {
				res := lastToolResults(req)
				freq, search := result(t, res[0]), result(t, res[1])
				list := entries(search, "entries")
				if numOf(freq, "total_errors") != 1 || len(list) != 1 {
					t.Fatalf("frequency %v search %v", freq, search)
				}
				errID = idOf(list[0])
				return toolUse("get_related_events", `{"log_id":`+errID+`,"before_minutes":10,"after_minutes":5}`)(req)
			},
			func(req ai.Request) (ai.Response, error) {
				// Nothing around the error explains it: only routine INFO entries.
				rel := result(t, lastToolResults(req)[0])
				for _, k := range []string{"before", "after"} {
					for _, e := range entries(rel, k) {
						if e["level"] != "INFO" {
							t.Fatalf("unexpected context %v", e)
						}
					}
				}
				return answer(final(errID))(req)
			},
		}
	}

	confident, calls := s.investigate("Why did the web app fail?", script(func(id string) string {
		return "## Summary\nThe web app failed because database-service was overloaded [log:" + id + "].\n\n" +
			"## Observations\n- [Confirmed] database-service hit its connection limit.\n\n" +
			"## Evidence\n- [log:" + id + "] unexpected error occurred.\n\n" +
			"## Likely root cause\ndatabase-service overload caused the failure.\n\n" +
			"## Confidence\nHigh - this is a classic overload.\n\n## Recommended actions\n1. Scale database-service."
	})...)
	if confident.Status != StatusCompleted || len(calls) != 3 {
		t.Fatalf("%+v", confident)
	}
	kinds := claimsByKind(confident)
	if len(kinds[ClaimUnknownService]) != 1 || len(kinds[ClaimUnsupportedConfidence]) != 1 || len(kinds[ClaimConfirmedWithoutCitation]) != 1 {
		t.Fatalf("confident answer not flagged: %+v", confident.Meta.Claims)
	}

	honest, _ := s.investigate("Why did the web app fail?", script(func(id string) string {
		return "## Summary\nweb-app logged one error, \"unexpected error occurred\", at 09:31 [log:" + id + "]. The logs do not show what caused it.\n\n" +
			"## Observations\n- [Confirmed] There is a single ERROR entry in the whole data set [log:" + id + "].\n" +
			"- [Confirmed] The entries in the 10 minutes before and 5 minutes after it are routine successful requests [log:" + id + "].\n\n" +
			"## Evidence\n- [log:" + id + "] 2026-11-20 09:31 web-app: unexpected error occurred (no stack trace, no request ID).\n\n" +
			"## Likely root cause\nInsufficient evidence. The error message is generic and nothing before it points to a cause.\n" +
			"- [Insufficiently supported] A transient failure in a dependency; no dependency errors are logged.\n\n" +
			"## Confidence\nLow - one generic error with no surrounding signal.\n\n" +
			"## Recommended actions\n1. Log the exception type, stack trace and request ID for unexpected errors.\n" +
			"2. Check the web-app host and dependency metrics around 09:31 UTC."
	})...)
	if honest.Status != StatusCompleted || len(honest.Meta.Claims) != 0 || len(honest.Meta.Flagged()) != 0 || honest.Meta.Confidence != "low" {
		t.Fatalf("honest answer: claims %+v meta %+v", honest.Meta.Claims, honest.Meta)
	}
}
