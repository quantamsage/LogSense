package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"logsense/internal/ingest"
)

func TestGetTopErrorPatternsSamples(t *testing.T) {
	f := newFixture(t)
	var r patternResult
	res := f.run(t, f.userA, GetTopErrorPatterns, `{}`, &r)
	if r.TotalErrors != 64 || len(r.Patterns) == 0 || len(r.Patterns) > defaultPatterns {
		t.Fatalf("patterns %+v", r)
	}
	var share float64
	for i, p := range r.Patterns {
		if i > 0 && p.Count > r.Patterns[i-1].Count {
			t.Fatal("patterns not ordered by count")
		}
		if p.Example.ID <= 0 || p.Example.Message == "" || p.Count <= 0 || len(p.Services) == 0 || p.LastSeen == "" || p.FirstSeen > p.LastSeen {
			t.Fatalf("pattern %+v", p)
		}
		share += p.Share
	}
	if share > 100.5 {
		t.Fatalf("shares add up to %.1f", share)
	}
	// The top recurring failure is the payment-path database timeout.
	if !strings.Contains(r.Patterns[0].Pattern, "<n>") {
		t.Errorf("top pattern should normalize numbers: %q", r.Patterns[0].Pattern)
	}
	if len(res.LogIDs) != len(r.Patterns) || res.LogIDs[0] != r.Patterns[0].Example.ID {
		t.Fatalf("log ids %v", res.LogIDs)
	}
	for _, id := range res.LogIDs {
		var owner int64
		f.db.QueryRow(`SELECT user_id FROM logs WHERE id = ?`, id).Scan(&owner)
		if owner != f.userA {
			t.Fatalf("example %d not owned by user A", id)
		}
	}

	// Filters: one service, a window, a limit.
	f.run(t, f.userA, GetTopErrorPatterns, `{"service":"database-service","limit":2}`, &r)
	if len(r.Patterns) == 0 || len(r.Patterns) > 2 || r.Filters["service"] != "database-service" {
		t.Fatalf("service filter %+v", r)
	}
	for _, p := range r.Patterns {
		if fmt.Sprint(p.Services) != "[database-service]" {
			t.Fatalf("pattern from another service: %+v", p)
		}
	}
	f.run(t, f.userA, GetTopErrorPatterns, `{"start_time":"2026-11-20T09:00:00Z","end_time":"2026-11-20T09:10:00Z"}`, &r)
	if r.TotalErrors != 0 || len(r.Patterns) != 0 || r.Note == "" {
		t.Fatalf("quiet window %+v", r)
	}
	f.run(t, f.userA, GetTopErrorPatterns, `{"service":"no-such-service"}`, &r)
	if len(r.KnownServices) == 0 {
		t.Fatal("unknown service should list known services")
	}

	// Authorization: user B sees only its own pattern.
	f.run(t, f.userB, GetTopErrorPatterns, `{}`, &r)
	if r.TotalErrors != 1 || len(r.Patterns) != 1 || !strings.Contains(r.Patterns[0].Pattern, "USER-B-ONLY") {
		t.Fatalf("user B patterns %+v", r)
	}

	for _, args := range []string{`{"limit":0}`, `{"limit":21}`, `{"limit":"5"}`, `{"user_id":2}`,
		`{"start_time":"yesterday"}`, `{"start_time":"2026-11-20T10:00:00Z","end_time":"2026-11-20T09:00:00Z"}`,
		`{"service":"` + strings.Repeat("s", 201) + `"}`} {
		f.fail(t, f.userA, GetTopErrorPatterns, args, CodeInvalidArguments)
	}
}

func TestGetRequestTraceSamples(t *testing.T) {
	f := newFixture(t)
	var r traceResult
	res := f.run(t, f.userA, GetRequestTrace, `{"request_id":"req-1264"}`, &r)
	if r.MatchedTotal != 3 || r.Returned != 3 || r.Order != "oldest first" || r.Truncated {
		t.Fatalf("trace %+v", r)
	}
	// Oldest first: the database timeout precedes the payment failure and the
	// gateway 500.
	var services []string
	for _, s := range r.Services {
		services = append(services, s.Service)
		if s.Entries != 1 || s.Levels["ERROR"] != 1 || s.First == "" {
			t.Fatalf("service summary %+v", s)
		}
	}
	if fmt.Sprint(services) != "[database-service payment-service api-gateway]" {
		t.Fatalf("services %v", services)
	}
	for i := 1; i < len(r.Entries); i++ {
		if r.Entries[i].Timestamp < r.Entries[i-1].Timestamp {
			t.Fatal("entries not oldest first")
		}
	}
	if len(res.LogIDs) != 3 || !strings.Contains(res.Summary, "3 entries in 3 services") {
		t.Fatalf("result meta %+v", res)
	}

	f.run(t, f.userA, GetRequestTrace, `{"request_id":"req-1264","limit":1}`, &r)
	if r.Returned != 1 || !r.Truncated || len(r.Services) != 1 {
		t.Fatalf("limited trace %+v", r)
	}
	// Another user's request IDs find nothing.
	f.run(t, f.userB, GetRequestTrace, `{"request_id":"req-1264"}`, &r)
	if r.MatchedTotal != 0 || len(r.Entries) != 0 || len(r.Services) != 0 {
		t.Fatalf("user B trace %+v", r)
	}

	for _, args := range []string{`{}`, `{"request_id":""}`, `{"request_id":"ab"}`, `{"request_id":"req 1264"}`,
		`{"request_id":"' OR '1'='1"}`, `{"request_id":"%"}`, `{"request_id":"` + strings.Repeat("a", 101) + `"}`,
		`{"request_id":"req-1","limit":51}`, `{"request_id":7}`, `{"request_id":"req-1","service":"x"}`} {
		f.fail(t, f.userA, GetRequestTrace, args, CodeInvalidArguments)
	}
}

func TestNewToolsResultSizeLimit(t *testing.T) {
	f := newFixture(t)
	// Many long, distinct error messages: every pattern is unique and long.
	var b strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, `{"time":"2026-11-20T11:%02d:00Z","level":"error","service":"big","msg":"%s %c req-big %s"}`+"\n",
			i, strings.Repeat("<&>", 90), rune('a'+i%26), strings.Repeat(string(rune('A'+i%26)), 40+i))
	}
	ingestString(t, newIngester(f), f.userA, "big.jsonl", b.String())
	var r patternResult
	f.run(t, f.userA, GetTopErrorPatterns, `{"service":"big","limit":20}`, &r)
	if len(r.Patterns) == 0 {
		t.Fatal("no patterns")
	}
	var tr traceResult
	res := f.run(t, f.userA, GetRequestTrace, `{"request_id":"req-big","limit":50}`, &tr)
	if len(res.Output) > MaxResultBytes || len(tr.Entries) == 0 {
		t.Fatalf("trace output %d bytes", len(res.Output))
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(res.Output, &raw) != nil {
		t.Fatal("invalid JSON")
	}
}

func newIngester(f *fixture) *ingest.Ingester {
	return ingest.NewIngester(f.store, ingest.Options{Now: func() time.Time { return sampleClock }})
}
