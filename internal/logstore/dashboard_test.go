package logstore

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The sample files are deterministic, so their aggregates are pinned here.
// Cross-checks: 474 = 225 + 237 + 12 stored records per file; the error
// series sums to ERROR + FATAL; database-service's 16 errors are 14 query
// timeouts, 1 pool-exhausted line and 1 syslog "FATAL:" line.
func samplesStore(t *testing.T) (*Store, int64) {
	t.Helper()
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	loadSamples(t, s, uid)
	// Another user with the same data: must never be counted for uid.
	loadSamples(t, s, addUser(t, db, "b@example.com"))
	return s, uid
}

func TestSampleAggregates(t *testing.T) {
	s, uid := samplesStore(t)
	ctx := context.Background()

	first, last, ok, err := s.DataSpan(ctx, uid)
	if err != nil || !ok || !first.Equal(ts("2026-11-20T09:00:15.598Z")) || !last.Equal(ts("2026-11-20T10:00:11.649Z")) {
		t.Fatalf("span %v %v %v %v", first, last, ok, err)
	}

	c, err := s.CountByLevel(ctx, uid, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want := LevelCounts{Total: 474, Debug: 38, Info: 327, Warn: 43, Error: 63, Fatal: 1, Unknown: 2, Undated: 2}
	if c != want {
		t.Fatalf("counts %+v, want %+v", c, want)
	}

	iv := ChooseInterval(last.Sub(first))
	series, err := s.ErrorSeries(ctx, uid, Filter{}, iv, first, last.Add(time.Microsecond))
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	peak := Bucket{}
	for _, b := range series {
		sum += b.Count
		if b.Count > peak.Count {
			peak = b
		}
	}
	if iv != Minute || len(series) != 61 || sum != c.Errors() || !peak.Start.Equal(ts("2026-11-20T09:26:00Z")) || peak.Count != 11 {
		t.Fatalf("series: interval %s, %d buckets, sum %d, peak %+v", iv, len(series), sum, peak)
	}
	if !series[0].Start.Equal(ts("2026-11-20T09:00:00Z")) || !series[60].Start.Equal(ts("2026-11-20T10:00:00Z")) {
		t.Fatalf("series bounds %v .. %v", series[0].Start, series[60].Start)
	}

	services, err := s.TopErrorServices(ctx, uid, Filter{}, 3)
	if err != nil {
		t.Fatal(err)
	}
	wantSvc := []ServiceErrors{{"database-service", 16, 72}, {"api-gateway", 15, 223}, {"payment-service", 14, 52}}
	if len(services) != 3 || services[0] != wantSvc[0] || services[1] != wantSvc[1] || services[2] != wantSvc[2] {
		t.Fatalf("services %+v", services)
	}

	msgs, err := s.TopErrorMessages(ctx, uid, Filter{}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 5 {
		t.Fatalf("%d message groups", len(msgs))
	}
	top := msgs[0]
	if top.Count != 14 || top.Pattern != "POST /api/payments <n> <n>ms request_id=req-<n> upstream=payment-service" ||
		strings.Join(top.Services, ",") != "api-gateway" || !strings.HasPrefix(top.Example, "POST /api/payments 500 ") {
		t.Fatalf("top message group %+v", top)
	}
	if msgs[2].Pattern != "query timeout after <n>ms table=payments" || msgs[3].Count != 9 || msgs[4].Count != 8 {
		t.Fatalf("message groups %+v", msgs)
	}

	recent, err := s.RecentErrors(ctx, uid, Filter{}, 2)
	if err != nil || len(recent) != 2 || recent[0].Level != "FATAL" ||
		recent[0].Message != "notification worker crashed: retry queue overflow (10000 messages)" {
		t.Fatalf("recent errors %+v %v", recent, err)
	}
}

func TestAggregatesRespectTimeRange(t *testing.T) {
	s, uid := samplesStore(t)
	ctx := context.Background()
	// The database incident: 09:20 to 09:30.
	f := mustNorm(t, Filter{Start: ts("2026-11-20T09:20:00Z"), End: ts("2026-11-20T09:30:00Z")})
	c, _ := s.CountByLevel(ctx, uid, f)
	series, _ := s.ErrorSeries(ctx, uid, f, Minute, f.Start, f.End)
	var sum int64
	for _, b := range series {
		sum += b.Count
	}
	if len(series) != 10 || sum != c.Errors() || c.Errors() != 45 || c.Undated != 0 {
		t.Fatalf("range: %d buckets, series sum %d, counts %+v", len(series), sum, c)
	}
	n, _ := s.CountLogs(ctx, uid, Filter{Levels: ErrorLevels, Start: f.Start, End: f.End})
	if n != c.Errors() {
		t.Fatalf("explorer count %d differs from dashboard %d", n, c.Errors())
	}
	services, _ := s.TopErrorServices(ctx, uid, f, 10)
	for _, svc := range services {
		if svc.Service == "notification-service" {
			t.Fatal("notification errors (09:41-09:50) counted in a 09:20-09:30 range")
		}
	}
}

func TestChooseInterval(t *testing.T) {
	for span, want := range map[time.Duration]Interval{
		0:                    Minute,
		time.Hour:            Minute,
		2 * time.Hour:        Minute,
		2*time.Hour + 1:      Hour,
		5 * 24 * time.Hour:   Hour,
		6 * 24 * time.Hour:   Day,
		180 * 24 * time.Hour: Day,
		400 * 24 * time.Hour: Month,
	} {
		if got := ChooseInterval(span); got != want {
			t.Errorf("ChooseInterval(%v) = %s, want %s", span, got, want)
		}
	}
}

func bucketCounts(bs []Bucket) string {
	parts := make([]string, len(bs))
	for i, b := range bs {
		parts[i] = strconv.FormatInt(b.Count, 10)
	}
	return strings.Join(parts, ",")
}

func TestErrorSeriesBucketing(t *testing.T) {
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	write(t, s, uid,
		entry{ts: "2026-11-20T23:59:59.999Z", level: "ERROR", message: "a"},
		entry{ts: "2026-11-21T00:00:00Z", level: "FATAL", message: "b"},
		entry{ts: "2026-11-21T00:30:00Z", level: "WARN", message: "not an error"},
		entry{ts: "2026-11-23T10:00:00Z", level: "ERROR", message: "c"},
		entry{ts: "2026-12-02T10:00:00Z", level: "ERROR", message: "d"},
	)
	ctx := context.Background()
	from, to := ts("2026-11-20T00:00:00Z"), ts("2026-11-24T00:00:00Z")

	day, _ := s.ErrorSeries(ctx, uid, Filter{}, Day, from, to)
	if got := bucketCounts(day); got != "1,1,0,1" {
		t.Fatalf("daily buckets %s", got)
	}
	hour, _ := s.ErrorSeries(ctx, uid, Filter{}, Hour, ts("2026-11-20T23:00:00Z"), ts("2026-11-21T01:00:00Z"))
	if got := bucketCounts(hour); got != "1,1" {
		t.Fatalf("hourly buckets %s", got)
	}
	month, _ := s.ErrorSeries(ctx, uid, Filter{}, Month, from, ts("2027-01-01T00:00:00Z"))
	if got := bucketCounts(month); got != "3,1" || !month[1].Start.Equal(ts("2026-12-01T00:00:00Z")) {
		t.Fatalf("monthly buckets %s", got)
	}
	// Ranges are capped so a chart never gets thousands of bars.
	capped, _ := s.ErrorSeries(ctx, uid, Filter{}, Minute, from, from.Add(48*time.Hour))
	if len(capped) != maxBuckets {
		t.Fatalf("uncapped series: %d buckets", len(capped))
	}
	if empty, _ := s.ErrorSeries(ctx, uid, Filter{}, Day, to, from); empty != nil {
		t.Fatal("reversed range returned buckets")
	}
}

func TestServiceNamesWithSeparators(t *testing.T) {
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	write(t, s, uid,
		entry{ts: "2026-11-20T09:00:00Z", level: "ERROR", service: "svc,with,commas", message: "boom 1"},
		entry{ts: "2026-11-20T09:00:01Z", level: "ERROR", service: "other", message: "boom 2"},
	)
	msgs, _ := s.TopErrorMessages(context.Background(), uid, Filter{}, 5)
	if len(msgs) != 1 || strings.Join(msgs[0].Services, "|") != "other|svc,with,commas" {
		t.Fatalf("services %+v", msgs)
	}
}

func TestEmptyUser(t *testing.T) {
	db := openDB(t)
	s := New(db)
	uid := addUser(t, db, "a@example.com")
	ctx := context.Background()
	if _, _, ok, err := s.DataSpan(ctx, uid); ok || err != nil {
		t.Fatalf("DataSpan ok=%v err=%v", ok, err)
	}
	c, _ := s.CountByLevel(ctx, uid, Filter{})
	svc, _ := s.TopErrorServices(ctx, uid, Filter{}, 5)
	msgs, _ := s.TopErrorMessages(ctx, uid, Filter{}, 5)
	if c != (LevelCounts{}) || len(svc) != 0 || len(msgs) != 0 {
		t.Fatalf("empty user aggregates: %+v %v %v", c, svc, msgs)
	}
}
