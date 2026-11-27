package logstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func mustNorm(t *testing.T, f Filter) Filter {
	t.Helper()
	n, err := f.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func messages(rows []LogRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Message
	}
	return out
}

func TestNormalize(t *testing.T) {
	f, err := Filter{
		Query: "  timeout ", Levels: []string{"error", "WARN", "error", " "}, Service: " api ",
		Start: ts("2026-11-20T09:00:00+03:00"),
	}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if f.Query != "timeout" || f.Service != "api" || strings.Join(f.Levels, ",") != "WARN,ERROR" {
		t.Fatalf("unexpected normalization: %+v", f)
	}
	if f.Start.Location() != time.UTC || f.Start.Hour() != 6 {
		t.Fatalf("start not converted to UTC: %v", f.Start)
	}
	all, _ := Filter{Levels: Levels}.Normalize()
	if all.Levels != nil {
		t.Fatal("selecting every level should mean no level restriction")
	}

	for name, bad := range map[string]Filter{
		"unknown level": {Levels: []string{"LOUD"}},
		"long query":    {Query: strings.Repeat("x", MaxQueryLength+1)},
		"nul byte":      {Query: "a\x00b"},
		"long service":  {Service: strings.Repeat("s", 201)},
		"bad range":     {Start: ts("2026-11-20T10:00:00Z"), End: ts("2026-11-20T09:00:00Z")},
		"empty range":   {Start: ts("2026-11-20T10:00:00Z"), End: ts("2026-11-20T10:00:00Z")},
		"negative id":   {UploadID: -1},
	} {
		if _, err := bad.Normalize(); !errors.Is(err, ErrInvalidFilter) {
			t.Errorf("%s: got %v, want ErrInvalidFilter", name, err)
		}
	}
}

func fixture(t *testing.T) (*Store, int64, int64) {
	t.Helper()
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	other := addUser(t, db, "b@example.com")
	write(t, s, uid,
		entry{ts: "2026-11-20T09:00:00Z", level: "INFO", service: "api", component: "http", message: "GET /health 200"},
		entry{ts: "2026-11-20T09:01:00Z", level: "WARN", service: "db", component: "pool", message: "pool 90% used"},
		entry{ts: "2026-11-20T09:02:00Z", level: "ERROR", service: "db", component: "query", message: "query timeout after 3000ms"},
		entry{ts: "2026-11-20T09:03:00Z", level: "ERROR", service: "api", component: "http", message: "POST /pay 500 upstream timeout"},
		entry{ts: "2026-11-20T09:04:00Z", level: "FATAL", service: "worker", component: "", message: "out of memory"},
		entry{ts: "", level: "", service: "", message: "=== banner without time ==="},
		entry{ts: "2026-11-20T09:05:00Z", level: "INFO", service: "api", component: "http", message: "user_name=o'brien saved", raw: `{"msg":"user_name=o'brien saved","request_id":"req-77"}`},
	)
	write(t, s, other,
		entry{ts: "2026-11-20T09:02:30Z", level: "ERROR", service: "db", component: "query", message: "query timeout other user"},
	)
	return s, uid, other
}

func search(t *testing.T, s *Store, uid int64, f Filter) []string {
	t.Helper()
	p, err := s.SearchLogs(context.Background(), uid, mustNorm(t, f), PageRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.CountLogs(context.Background(), uid, mustNorm(t, f))
	if err != nil || n != int64(len(p.Entries)) {
		t.Fatalf("CountLogs = %d (%v), page has %d", n, err, len(p.Entries))
	}
	return messages(p.Entries)
}

func TestFiltersCombine(t *testing.T) {
	s, uid, _ := fixture(t)
	cases := []struct {
		name string
		f    Filter
		want []string
	}{
		{"all, newest first, undated last", Filter{}, []string{
			"user_name=o'brien saved", "out of memory", "POST /pay 500 upstream timeout",
			"query timeout after 3000ms", "pool 90% used", "GET /health 200", "=== banner without time ==="}},
		{"search", Filter{Query: "timeout"}, []string{"POST /pay 500 upstream timeout", "query timeout after 3000ms"}},
		{"search is case-insensitive", Filter{Query: "TIMEOUT"}, []string{"POST /pay 500 upstream timeout", "query timeout after 3000ms"}},
		{"search + service", Filter{Query: "timeout", Service: "db"}, []string{"query timeout after 3000ms"}},
		{"levels", Filter{Levels: []string{"ERROR", "FATAL"}}, []string{"out of memory", "POST /pay 500 upstream timeout", "query timeout after 3000ms"}},
		{"levels + component", Filter{Levels: []string{"ERROR"}, Component: "http"}, []string{"POST /pay 500 upstream timeout"}},
		{"time range is [start, end)", Filter{Start: ts("2026-11-20T09:01:00Z"), End: ts("2026-11-20T09:03:00Z")},
			[]string{"query timeout after 3000ms", "pool 90% used"}},
		{"time range excludes undated", Filter{Start: ts("2000-01-01T00:00:00Z")}, nil},
		{"everything together", Filter{Query: "timeout", Levels: []string{"ERROR"}, Service: "api", Component: "http",
			Start: ts("2026-11-20T09:00:00Z"), End: ts("2026-11-20T10:00:00Z")}, []string{"POST /pay 500 upstream timeout"}},
		{"search raw line", Filter{Query: "req-77"}, []string{"user_name=o'brien saved"}},
		{"no match", Filter{Query: "nothing like this"}, nil},
	}
	for _, tc := range cases {
		got := search(t, s, uid, tc.f)
		if tc.name == "time range excludes undated" {
			if len(got) != 6 {
				t.Errorf("%s: got %d entries, want the 6 dated ones", tc.name, len(got))
			}
			continue
		}
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%s:\n got  %q\n want %q", tc.name, got, tc.want)
		}
	}
}

func TestSearchEscaping(t *testing.T) {
	s, uid, _ := fixture(t)
	cases := map[string][]string{
		"90%":       {"pool 90% used"},           // % is literal (FTS path)
		"%":         {"pool 90% used"},           // % is literal (LIKE path)
		"_":         {"user_name=o'brien saved"}, // _ is literal, not "any character"
		"o'brien":   {"user_name=o'brien saved"}, // quotes are data
		"'":         {"user_name=o'brien saved"},
		`"pool"`:    nil,                         // quote characters are searched literally
		`"req-77"`:  {"user_name=o'brien saved"}, // ...and match where they really occur (raw JSON)
		"req-77":    {"user_name=o'brien saved"},
		"AND":       nil, // FTS operators are plain text
		"pool OR x": nil,
		"time*":     nil,
		"NEAR(a b)": nil,
		"\\":        nil,
	}
	for q, want := range cases {
		got := search(t, s, uid, Filter{Query: q})
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("query %q: got %q, want %q", q, got, want)
		}
	}
}

func TestInjectionAttemptsAreData(t *testing.T) {
	s, uid, _ := fixture(t)
	attacks := []string{
		"' OR '1'='1", "x'); DROP TABLE logs; --", "\" OR 1=1 --", "1 UNION SELECT password_hash FROM users",
		"api' --", "*", "%' OR user_id != '0",
	}
	for _, a := range attacks {
		for _, f := range []Filter{{Query: a}, {Service: a}, {Component: a}} {
			if got := search(t, s, uid, f); len(got) != 0 {
				t.Errorf("filter %+v matched %q", f, got)
			}
		}
		if _, err := (Filter{Levels: []string{a}}).Normalize(); !errors.Is(err, ErrInvalidFilter) {
			t.Errorf("level %q accepted", a)
		}
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&n)
	if n != 8 {
		t.Fatalf("logs table changed: %d rows", n)
	}
}

func TestIsolationBetweenUsers(t *testing.T) {
	s, uid, other := fixture(t)
	if got := search(t, s, other, Filter{}); strings.Join(got, "|") != "query timeout other user" {
		t.Fatalf("other user sees %q", got)
	}
	if got := search(t, s, uid, Filter{Query: "other user"}); len(got) != 0 {
		t.Fatalf("user sees another user's entry: %q", got)
	}
	p, _ := s.SearchLogs(context.Background(), other, Filter{}, PageRequest{})
	if _, err := s.GetLog(context.Background(), uid, p.Entries[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("GetLog returned another user's entry")
	}
	svcs, _ := s.Services(context.Background(), other)
	if strings.Join(svcs, ",") != "db" {
		t.Fatalf("services leaked: %v", svcs)
	}
}

func TestKeysetPagination(t *testing.T) {
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	var entries []entry
	// 23 entries: duplicate timestamps (ties broken by id) and 3 undated.
	for i := 0; i < 20; i++ {
		entries = append(entries, entry{ts: fmt.Sprintf("2026-11-20T09:%02d:00Z", i/2), level: "INFO", message: fmt.Sprintf("m%02d", i)})
	}
	for i := 20; i < 23; i++ {
		entries = append(entries, entry{message: fmt.Sprintf("m%02d", i)})
	}
	write(t, s, uid, entries...)

	for _, asc := range []bool{false, true} {
		// Walk forward with After cursors.
		var forward []string
		req := PageRequest{Limit: 5, Asc: asc}
		pages := 0
		for {
			p, err := s.SearchLogs(context.Background(), uid, Filter{}, req)
			if err != nil {
				t.Fatal(err)
			}
			pages++
			if pages > 1 && !p.HasPrev {
				t.Fatal("HasPrev false on a later page")
			}
			forward = append(forward, messages(p.Entries)...)
			if !p.HasMore {
				break
			}
			last := p.Last()
			req.After = &last
		}
		if len(forward) != 23 || pages != 5 {
			t.Fatalf("asc=%v: %d entries over %d pages", asc, len(forward), pages)
		}
		seen := map[string]bool{}
		for _, m := range forward {
			if seen[m] {
				t.Fatalf("asc=%v: %s returned twice", asc, m)
			}
			seen[m] = true
		}
		// Undated entries come last newest-first, first oldest-first.
		if asc && forward[0] != "m20" || !asc && forward[22] != "m20" {
			t.Fatalf("asc=%v: undated entries misplaced: %v", asc, forward)
		}

		// Walk back from the end with Before cursors: same pages, reversed.
		var backward []string
		req = PageRequest{Limit: 5, Asc: asc}
		p, _ := s.SearchLogs(context.Background(), uid, Filter{}, req)
		for p.HasMore {
			last := p.Last()
			p, _ = s.SearchLogs(context.Background(), uid, Filter{}, PageRequest{Limit: 5, Asc: asc, After: &last})
		}
		backward = append(messages(p.Entries), backward...)
		for p.HasPrev {
			first := p.First()
			p, _ = s.SearchLogs(context.Background(), uid, Filter{}, PageRequest{Limit: 5, Asc: asc, Before: &first})
			backward = append(messages(p.Entries), backward...)
		}
		if strings.Join(backward, ",") != strings.Join(forward, ",") {
			t.Fatalf("asc=%v: backward walk differs:\n%v\n%v", asc, backward, forward)
		}
	}
}

func TestCursorRoundTrip(t *testing.T) {
	for _, c := range []Cursor{{ID: 7}, {Timestamp: ts("2026-11-20T09:00:00Z"), ID: 42}} {
		got, err := ParseCursor(c.String())
		if err != nil || got != c {
			t.Errorf("round trip %v: %v %v", c, got, err)
		}
	}
	for _, bad := range []string{"", "x", "-_0", "-_-3", "2026-13-01_5", "-_1 OR 1=1", "nope_1"} {
		if _, err := ParseCursor(bad); !errors.Is(err, ErrInvalidFilter) {
			t.Errorf("ParseCursor(%q) accepted", bad)
		}
	}
}

func TestSurrounding(t *testing.T) {
	s, uid, _ := fixture(t)
	p, _ := s.SearchLogs(context.Background(), uid, mustNorm(t, Filter{Query: "query timeout"}), PageRequest{})
	e, err := s.GetLog(context.Background(), uid, p.Entries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if e.Filename != "test.log" || !strings.Contains(e.RawContent, "query timeout") {
		t.Fatalf("GetLog fields: %+v", e)
	}
	before, after, err := s.Surrounding(context.Background(), uid, e, false, 2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(messages(before), "|") != "GET /health 200|pool 90% used" ||
		strings.Join(messages(after), "|") != "POST /pay 500 upstream timeout|out of memory" {
		t.Fatalf("surrounding: %q / %q", messages(before), messages(after))
	}
	before, after, _ = s.Surrounding(context.Background(), uid, e, true, 5)
	if strings.Join(messages(before), "|") != "pool 90% used" || len(after) != 0 {
		t.Fatalf("same-service surrounding: %q / %q", messages(before), messages(after))
	}

	// Undated entries: neighbours are adjacent lines of the same upload.
	p, _ = s.SearchLogs(context.Background(), uid, mustNorm(t, Filter{Query: "banner"}), PageRequest{})
	banner, _ := s.GetLog(context.Background(), uid, p.Entries[0].ID)
	before, after, _ = s.Surrounding(context.Background(), uid, banner, false, 1)
	if strings.Join(messages(before), "|") != "out of memory" || strings.Join(messages(after), "|") != "user_name=o'brien saved" {
		t.Fatalf("undated surrounding: %q / %q", messages(before), messages(after))
	}
}

func TestFacets(t *testing.T) {
	s, uid, _ := fixture(t)
	svcs, _ := s.Services(context.Background(), uid)
	comps, _ := s.Components(context.Background(), uid)
	if strings.Join(svcs, ",") != "api,db,worker" || strings.Join(comps, ",") != "http,pool,query" {
		t.Fatalf("facets: %v %v", svcs, comps)
	}
}
