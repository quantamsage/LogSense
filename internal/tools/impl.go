package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	"logsense/internal/logstore"
)

// ------------------------------------------------------------------ search_logs / get_service_logs

type searchArgs struct {
	Query     string `json:"query"`
	Level     string `json:"level"`
	Service   string `json:"service"`
	Component string `json:"component"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	Limit     *int   `json:"limit"`
}

type serviceArgs struct {
	Service   string `json:"service"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	Level     string `json:"level"`
	Limit     *int   `json:"limit"`
}

type listResult struct {
	MatchedTotal  int64             `json:"matched_total"`
	Returned      int               `json:"returned"`
	Order         string            `json:"order"`
	Truncated     bool              `json:"truncated"`
	Filters       map[string]string `json:"filters,omitempty"`
	Entries       []entry           `json:"entries"`
	KnownServices []string          `json:"known_services,omitempty"`
	Note          string            `json:"note,omitempty"`
}

func (e *Executor) searchLogs(ctx context.Context, userID int64, raw json.RawMessage) (output, error) {
	var a searchArgs
	if err := decodeArgs(raw, &a); err != nil {
		return output{}, err
	}
	var err error
	f := logstore.Filter{Query: a.Query}
	if f.Service, err = nameArg("service", a.Service, false); err != nil {
		return output{}, err
	}
	if f.Component, err = nameArg("component", a.Component, false); err != nil {
		return output{}, err
	}
	return e.listLogs(ctx, userID, f, a.Level, a.StartTime, a.EndTime, a.Limit)
}

func (e *Executor) getServiceLogs(ctx context.Context, userID int64, raw json.RawMessage) (output, error) {
	var a serviceArgs
	if err := decodeArgs(raw, &a); err != nil {
		return output{}, err
	}
	svc, err := nameArg("service", a.Service, true)
	if err != nil {
		return output{}, err
	}
	return e.listLogs(ctx, userID, logstore.Filter{Service: svc}, a.Level, a.StartTime, a.EndTime, a.Limit)
}

// listLogs is shared by search_logs and get_service_logs.
func (e *Executor) listLogs(ctx context.Context, userID int64, f logstore.Filter, lvl, start, end string, lim *int) (output, error) {
	l, err := level(lvl)
	if err != nil {
		return output{}, err
	}
	if l != "" {
		f.Levels = []string{l}
	}
	if f.Start, f.End, err = timeRange("start_time", "end_time", start, end); err != nil {
		return output{}, err
	}
	n, err := limit(lim, DefaultLimit, MaxLimit)
	if err != nil {
		return output{}, err
	}
	if f, err = f.Normalize(); err != nil {
		return output{}, err
	}
	page, err := e.store.SearchLogs(ctx, userID, f, logstore.PageRequest{Limit: n})
	if err != nil {
		return output{}, err
	}
	total, err := e.store.CountLogs(ctx, userID, f)
	if err != nil {
		return output{}, err
	}
	entries, ids := toEntries(page.Entries)
	res := listResult{
		MatchedTotal: total, Returned: len(entries), Order: "newest first",
		Truncated: page.HasMore, Filters: describeFilter(f), Entries: entries,
		KnownServices: e.serviceHint(ctx, userID, f.Service, total),
	}
	if len(res.KnownServices) > 0 {
		res.Note = "no entries have this service name; known_services lists the names that exist"
	}
	summary := fmt.Sprintf("%d of %d matching entries", len(entries), total)
	return output{
		payload: res, summary: summary, logIDs: ids, truncated: page.HasMore, items: len(entries),
		shrink: func(keep int) (any, []int64) {
			r := res
			r.Entries, r.Returned, r.Truncated = entries[:keep], keep, true
			return r, ids[:keep]
		},
	}, nil
}

func describeFilter(f logstore.Filter) map[string]string {
	m := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			m[k] = v
		}
	}
	set("query", truncate(f.Query, 200))
	if len(f.Levels) == 1 {
		set("level", f.Levels[0])
	}
	set("service", clipName(f.Service))
	set("component", clipName(f.Component))
	set("start_time", formatTime(f.Start))
	set("end_time", formatTime(f.End))
	if len(m) == 0 {
		return nil
	}
	return m
}

// ------------------------------------------------------------------ get_log_details

type logIDArgs struct {
	LogID *int64 `json:"log_id"`
}

type detailResult struct {
	ID               int64  `json:"id"`
	Timestamp        string `json:"timestamp,omitempty"`
	Level            string `json:"level,omitempty"`
	Service          string `json:"service,omitempty"`
	Component        string `json:"component,omitempty"`
	Source           string `json:"source,omitempty"`
	Message          string `json:"message"`
	MessageTruncated bool   `json:"message_truncated,omitempty"`
	RawContent       string `json:"raw_content"`
	RawTruncated     bool   `json:"raw_truncated,omitempty"`
	Structured       bool   `json:"structured"`
	UploadID         int64  `json:"upload_id"`
	File             string `json:"file"`
	LineNumber       int    `json:"line_number"`
}

func requiredLogID(p *int64) (int64, error) {
	if p == nil {
		return 0, invalid("log_id is required")
	}
	if *p < 1 {
		return 0, invalid("log_id must be a positive integer")
	}
	return *p, nil
}

func (e *Executor) getLogDetails(ctx context.Context, userID int64, raw json.RawMessage) (output, error) {
	var a logIDArgs
	if err := decodeArgs(raw, &a); err != nil {
		return output{}, err
	}
	id, err := requiredLogID(a.LogID)
	if err != nil {
		return output{}, err
	}
	// GetLog filters by user: another user's entry is indistinguishable from
	// one that does not exist.
	le, err := e.store.GetLog(ctx, userID, id)
	if err != nil {
		return output{}, err
	}
	msg, msgCut := clip(le.Message, detailMessageChars)
	rawLine, rawCut := clip(le.RawContent, detailRawChars)
	res := detailResult{
		ID: le.ID, Timestamp: formatTime(le.Timestamp), Level: le.Level,
		Service: clipName(le.Service), Component: clipName(le.Component), Source: clipName(le.Source),
		Message: msg, MessageTruncated: msgCut, RawContent: rawLine, RawTruncated: rawCut,
		Structured: le.Structured, UploadID: le.UploadID, File: le.Filename, LineNumber: le.LineNumber,
	}
	return output{
		payload: res, summary: fmt.Sprintf("entry %d", id), logIDs: []int64{id}, truncated: msgCut || rawCut,
		// Text that escapes heavily in JSON (<, >, control characters) can
		// still exceed the byte limit; shorten the raw line and message then.
		items: detailRawChars,
		shrink: func(keep int) (any, []int64) {
			r := res
			r.RawContent, _ = clip(le.RawContent, keep)
			r.Message, _ = clip(le.Message, min(keep/2, detailMessageChars))
			r.RawTruncated = r.RawTruncated || r.RawContent != le.RawContent
			r.MessageTruncated = r.MessageTruncated || r.Message != le.Message
			return r, []int64{id}
		},
	}, nil
}

// ------------------------------------------------------------------ get_error_frequency

type frequencyArgs struct {
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	Service   string `json:"service"`
	Interval  string `json:"interval"`
}

type bucketJSON struct {
	Start string `json:"start"`
	Count int64  `json:"count"`
}

type frequencyResult struct {
	Interval      string       `json:"interval"`
	Start         string       `json:"start,omitempty"`
	End           string       `json:"end,omitempty"`
	Service       string       `json:"service,omitempty"`
	TotalErrors   int64        `json:"total_errors"`
	Peak          *bucketJSON  `json:"peak,omitempty"`
	Buckets       []bucketJSON `json:"buckets"`
	KnownServices []string     `json:"known_services,omitempty"`
	Note          string       `json:"note,omitempty"`
}

var intervals = map[string]logstore.Interval{"minute": logstore.Minute, "hour": logstore.Hour, "day": logstore.Day}

func (e *Executor) getErrorFrequency(ctx context.Context, userID int64, raw json.RawMessage) (output, error) {
	var a frequencyArgs
	if err := decodeArgs(raw, &a); err != nil {
		return output{}, err
	}
	svc, err := nameArg("service", a.Service, false)
	if err != nil {
		return output{}, err
	}
	var iv logstore.Interval
	if a.Interval != "" {
		var ok bool
		if iv, ok = intervals[a.Interval]; !ok {
			return output{}, invalid("interval must be one of minute, hour, day")
		}
	}
	from, to, err := timeRange("start_time", "end_time", a.StartTime, a.EndTime)
	if err != nil {
		return output{}, err
	}
	if from.IsZero() || to.IsZero() {
		first, last, ok, err := e.store.DataSpan(ctx, userID)
		if err != nil {
			return output{}, err
		}
		if !ok {
			res := frequencyResult{Interval: string(iv), Buckets: []bucketJSON{}, Note: "no log entries with timestamps exist"}
			return output{payload: res, summary: "no dated entries"}, nil
		}
		if from.IsZero() {
			from = first
		}
		if to.IsZero() {
			to = last.Add(time.Microsecond) // the end is exclusive
		}
		if !from.Before(to) {
			return output{}, invalid("the time range is empty: start_time must be before the end of the data (%s)", formatTime(last))
		}
	}
	if iv == "" {
		iv = logstore.ChooseInterval(to.Sub(from))
		if iv == logstore.Month {
			iv = logstore.Day
		}
	}
	if n := bucketCount(iv, from, to); n > MaxBuckets {
		return output{}, invalid("%s buckets over this range would be %d, more than %d; use a larger interval or a shorter range", iv, n, MaxBuckets)
	}
	series, err := e.store.ErrorSeries(ctx, userID, logstore.Filter{Service: svc}, iv, from, to)
	if err != nil {
		return output{}, err
	}
	res := frequencyResult{Interval: string(iv), Start: formatTime(from), End: formatTime(to), Service: clipName(svc), Buckets: []bucketJSON{}}
	for _, b := range series {
		bj := bucketJSON{Start: formatTime(b.Start), Count: b.Count}
		res.Buckets = append(res.Buckets, bj)
		res.TotalErrors += b.Count
		if res.Peak == nil || b.Count > res.Peak.Count {
			p := bj
			res.Peak = &p
		}
	}
	if res.TotalErrors == 0 {
		res.Peak = nil
		res.KnownServices = e.serviceHint(ctx, userID, svc, 0)
	}
	summary := fmt.Sprintf("%d errors in %d %s buckets", res.TotalErrors, len(res.Buckets), iv)
	return output{payload: res, summary: summary}, nil
}

func bucketCount(iv logstore.Interval, from, to time.Time) int {
	n := 0
	for b := iv.Truncate(from); b.Before(to); b = iv.Next(b) {
		n++
		if n > MaxBuckets {
			break
		}
	}
	return n
}

// ------------------------------------------------------------------ compare_error_periods

type compareArgs struct {
	FirstStart  string `json:"first_period_start"`
	FirstEnd    string `json:"first_period_end"`
	SecondStart string `json:"second_period_start"`
	SecondEnd   string `json:"second_period_end"`
	Service     string `json:"service"`
}

type periodStats struct {
	Start        string `json:"start"`
	End          string `json:"end"`
	Errors       int64  `json:"errors"` // ERROR + FATAL
	Fatal        int64  `json:"fatal"`
	Warnings     int64  `json:"warnings"`
	TotalEntries int64  `json:"total_entries"`
}

type change struct {
	Absolute int64 `json:"absolute"`
	// Percent is the change relative to the first period, rounded to one
	// decimal. It is null when the first period had no errors.
	Percent *float64 `json:"percent"`
	Trend   string   `json:"trend"`
}

type compareResult struct {
	Service        string      `json:"service,omitempty"`
	FirstPeriod    periodStats `json:"first_period"`
	SecondPeriod   periodStats `json:"second_period"`
	ErrorChange    change      `json:"error_change"`
	PeriodsOverlap bool        `json:"periods_overlap,omitempty"`
	KnownServices  []string    `json:"known_services,omitempty"`
	Note           string      `json:"note,omitempty"`
}

func (e *Executor) compareErrorPeriods(ctx context.Context, userID int64, raw json.RawMessage) (output, error) {
	var a compareArgs
	if err := decodeArgs(raw, &a); err != nil {
		return output{}, err
	}
	svc, err := nameArg("service", a.Service, false)
	if err != nil {
		return output{}, err
	}
	var t [4]time.Time
	for i, p := range []struct{ name, value string }{
		{"first_period_start", a.FirstStart}, {"first_period_end", a.FirstEnd},
		{"second_period_start", a.SecondStart}, {"second_period_end", a.SecondEnd},
	} {
		if t[i], err = requiredTime(p.name, p.value); err != nil {
			return output{}, err
		}
	}
	if !t[0].Before(t[1]) {
		return output{}, invalid("first_period_start must be before first_period_end")
	}
	if !t[2].Before(t[3]) {
		return output{}, invalid("second_period_start must be before second_period_end")
	}
	stats := func(from, to time.Time) (periodStats, error) {
		c, err := e.store.CountByLevel(ctx, userID, logstore.Filter{Service: svc, Start: from, End: to})
		return periodStats{Start: formatTime(from), End: formatTime(to), Errors: c.Errors(), Fatal: c.Fatal,
			Warnings: c.Warn, TotalEntries: c.Total}, err
	}
	first, err := stats(t[0], t[1])
	if err != nil {
		return output{}, err
	}
	second, err := stats(t[2], t[3])
	if err != nil {
		return output{}, err
	}
	res := compareResult{
		Service: clipName(svc), FirstPeriod: first, SecondPeriod: second,
		ErrorChange:    compareCounts(first.Errors, second.Errors),
		PeriodsOverlap: t[0].Before(t[3]) && t[2].Before(t[1]),
		KnownServices:  e.serviceHint(ctx, userID, svc, first.TotalEntries+second.TotalEntries),
	}
	if d1, d2 := t[1].Sub(t[0]), t[3].Sub(t[2]); d1 != d2 {
		res.Note = fmt.Sprintf("the periods differ in length (%s vs %s); compare rates with care", d1, d2)
	}
	summary := fmt.Sprintf("%d → %d errors (%s)", first.Errors, second.Errors, res.ErrorChange.Trend)
	return output{payload: res, summary: summary}, nil
}

// compareCounts defines the zero-baseline behaviour: 0 → 0 is "no change"
// with 0 %, and 0 → n is "new errors" with a null percentage, since growth
// from nothing has no meaningful ratio.
func compareCounts(first, second int64) change {
	c := change{Absolute: second - first}
	switch {
	case first == 0 && second == 0:
		zero := 0.0
		c.Percent, c.Trend = &zero, "no change"
	case first == 0:
		c.Trend = "new errors (no baseline)"
	default:
		p := math.Round(float64(second-first)/float64(first)*1000) / 10
		c.Percent = &p
		switch {
		case second > first:
			c.Trend = "increase"
		case second < first:
			c.Trend = "decrease"
		default:
			c.Trend = "no change"
		}
	}
	return c
}

// ------------------------------------------------------------------ get_related_events

type relatedArgs struct {
	LogID         *int64 `json:"log_id"`
	BeforeMinutes *int   `json:"before_minutes"`
	AfterMinutes  *int   `json:"after_minutes"`
	Limit         *int   `json:"limit"`
}

type relatedResult struct {
	Anchor      entry   `json:"anchor"`
	WindowStart string  `json:"window_start,omitempty"`
	WindowEnd   string  `json:"window_end,omitempty"`
	Before      []entry `json:"before"`
	After       []entry `json:"after"`
	MoreBefore  bool    `json:"more_before"`
	MoreAfter   bool    `json:"more_after"`
	Truncated   bool    `json:"truncated"`
	Note        string  `json:"note,omitempty"`
	Order       string  `json:"order"`
}

func minutes(name string, p *int) (time.Duration, error) {
	if p == nil {
		return 5 * time.Minute, nil
	}
	if *p < 0 || *p > MaxContextMinutes {
		return 0, invalid("%s must be between 0 and %d", name, MaxContextMinutes)
	}
	return time.Duration(*p) * time.Minute, nil
}

func (e *Executor) getRelatedEvents(ctx context.Context, userID int64, raw json.RawMessage) (output, error) {
	var a relatedArgs
	if err := decodeArgs(raw, &a); err != nil {
		return output{}, err
	}
	id, err := requiredLogID(a.LogID)
	if err != nil {
		return output{}, err
	}
	before, err := minutes("before_minutes", a.BeforeMinutes)
	if err != nil {
		return output{}, err
	}
	after, err := minutes("after_minutes", a.AfterMinutes)
	if err != nil {
		return output{}, err
	}
	n, err := limit(a.Limit, DefaultLimit, MaxLimit)
	if err != nil {
		return output{}, err
	}
	// Authorization: the anchor must belong to the user; otherwise it is
	// reported exactly like a missing entry.
	anchor, err := e.store.GetLog(ctx, userID, id)
	if err != nil {
		return output{}, err
	}
	nBefore := (n + 1) / 2
	nAfter := n - nBefore
	res := relatedResult{Anchor: toEntry(anchor.LogRow), Order: "oldest first"}

	var prevRows, nextRows []logstore.LogRow
	if anchor.Timestamp.IsZero() {
		prevRows, nextRows, err = e.store.Surrounding(ctx, userID, anchor, false, nBefore)
		if err != nil {
			return output{}, err
		}
		if len(nextRows) > nAfter {
			nextRows = nextRows[:nAfter]
		}
		res.Note = "this entry has no timestamp, so the adjacent lines of the same file are shown instead of a time window"
	} else {
		ts := anchor.Timestamp
		windowStart, windowEnd := ts.Add(-before), ts.Add(after).Add(time.Microsecond)
		res.WindowStart, res.WindowEnd = formatTime(windowStart), formatTime(ts.Add(after))
		c := logstore.Cursor{Timestamp: ts, ID: anchor.ID}
		prev, err := e.store.SearchLogs(ctx, userID, logstore.Filter{Start: windowStart},
			logstore.PageRequest{Limit: nBefore, Asc: true, Before: &c})
		if err != nil {
			return output{}, err
		}
		prevRows, res.MoreBefore = prev.Entries, prev.HasPrev
		if nAfter > 0 {
			next, err := e.store.SearchLogs(ctx, userID, logstore.Filter{End: windowEnd},
				logstore.PageRequest{Limit: nAfter, Asc: true, After: &c})
			if err != nil {
				return output{}, err
			}
			nextRows, res.MoreAfter = next.Entries, next.HasMore
		}
	}
	beforeEntries, beforeIDs := toEntries(prevRows)
	afterEntries, afterIDs := toEntries(nextRows)
	res.Before, res.After = beforeEntries, afterEntries
	res.Truncated = res.MoreBefore || res.MoreAfter
	ids := append(append([]int64{anchor.ID}, beforeIDs...), afterIDs...)
	summary := fmt.Sprintf("%d before, %d after entry %d", len(beforeEntries), len(afterEntries), id)
	return output{
		payload: res, summary: summary, logIDs: ids, truncated: res.Truncated,
		items: max(len(beforeEntries), len(afterEntries)),
		shrink: func(keep int) (any, []int64) {
			r := res
			// Keep the events nearest the anchor on each side.
			b, a := beforeEntries, afterEntries
			if len(b) > keep {
				b = b[len(b)-keep:]
			}
			if len(a) > keep {
				a = a[:keep]
			}
			r.Before, r.After, r.Truncated = b, a, true
			keptIDs := []int64{anchor.ID}
			for _, x := range b {
				keptIDs = append(keptIDs, x.ID)
			}
			for _, x := range a {
				keptIDs = append(keptIDs, x.ID)
			}
			return r, keptIDs
		},
	}, nil
}

// serviceHint lists the user's services when a service filter matched
// nothing, so the model can correct a misspelt name.
func (e *Executor) serviceHint(ctx context.Context, userID int64, service string, matched int64) []string {
	if service == "" || matched > 0 {
		return nil
	}
	names, err := e.store.Services(ctx, userID)
	if err != nil {
		return nil
	}
	for _, n := range names {
		if n == service {
			return nil // the service exists; there was just nothing in range
		}
	}
	sort.Strings(names)
	if len(names) > maxServiceHints {
		names = names[:maxServiceHints]
	}
	for i := range names {
		names[i] = clipName(names[i])
	}
	return names
}
