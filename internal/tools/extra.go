package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	"logsense/internal/logstore"
)

// ------------------------------------------------------------------ get_top_error_patterns

const (
	defaultPatterns = 10
	maxPatterns     = 20
)

type patternArgs struct {
	Service   string `json:"service"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	Limit     *int   `json:"limit"`
}

type patternJSON struct {
	Pattern   string   `json:"pattern"`
	Count     int64    `json:"count"`
	Share     float64  `json:"share_percent"`
	Services  []string `json:"services"`
	FirstSeen string   `json:"first_seen,omitempty"`
	LastSeen  string   `json:"last_seen,omitempty"`
	Example   entry    `json:"latest_example"`
}

type patternResult struct {
	TotalErrors   int64             `json:"total_errors"`
	Filters       map[string]string `json:"filters,omitempty"`
	Patterns      []patternJSON     `json:"patterns"`
	KnownServices []string          `json:"known_services,omitempty"`
	Note          string            `json:"note,omitempty"`
}

func (e *Executor) getTopErrorPatterns(ctx context.Context, userID int64, raw json.RawMessage) (output, error) {
	var a patternArgs
	if err := decodeArgs(raw, &a); err != nil {
		return output{}, err
	}
	var (
		f   logstore.Filter
		err error
	)
	if f.Service, err = nameArg("service", a.Service, false); err != nil {
		return output{}, err
	}
	if f.Start, f.End, err = timeRange("start_time", "end_time", a.StartTime, a.EndTime); err != nil {
		return output{}, err
	}
	n, err := limit(a.Limit, defaultPatterns, maxPatterns)
	if err != nil {
		return output{}, err
	}
	if f, err = f.Normalize(); err != nil {
		return output{}, err
	}
	counts, err := e.store.CountByLevel(ctx, userID, f)
	if err != nil {
		return output{}, err
	}
	groups, err := e.store.TopErrorMessages(ctx, userID, f, n)
	if err != nil {
		return output{}, err
	}
	res := patternResult{TotalErrors: counts.Errors(), Filters: describeFilter(f), Patterns: []patternJSON{},
		KnownServices: e.serviceHint(ctx, userID, f.Service, counts.Total)}
	var ids []int64
	for _, g := range groups {
		pat, _ := clip(g.Pattern, listMessageChars)
		msg, cut := clip(g.Example, listMessageChars)
		p := patternJSON{Pattern: pat, Count: g.Count, Services: []string{},
			FirstSeen: formatTime(g.FirstSeen), LastSeen: formatTime(g.LastSeen),
			Example: entry{ID: g.ExampleID, Timestamp: formatTime(g.LastSeen), Message: msg, MessageTruncated: cut}}
		if res.TotalErrors > 0 {
			p.Share = math.Round(float64(g.Count)/float64(res.TotalErrors)*1000) / 10
		}
		for i, s := range g.Services {
			if i >= 10 {
				break
			}
			p.Services = append(p.Services, clipName(s))
		}
		res.Patterns = append(res.Patterns, p)
		if g.ExampleID > 0 {
			ids = append(ids, g.ExampleID)
		}
	}
	if len(res.Patterns) == 0 {
		res.Note = "no ERROR or FATAL entries match these filters"
	}
	summary := fmt.Sprintf("%d patterns over %d errors", len(res.Patterns), res.TotalErrors)
	return output{
		payload: res, summary: summary, logIDs: ids, items: len(res.Patterns),
		shrink: func(keep int) (any, []int64) {
			r := res
			r.Patterns = res.Patterns[:keep]
			var kept []int64
			for _, p := range r.Patterns {
				if p.Example.ID > 0 {
					kept = append(kept, p.Example.ID)
				}
			}
			return r, kept
		},
	}, nil
}

// ------------------------------------------------------------------ get_request_trace

const defaultTraceEntries = 30

// requestIDRe restricts request IDs to the characters such IDs use, so the
// argument can only ever be a literal search term.
var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9._:\-]{3,100}$`)

type traceArgs struct {
	RequestID string `json:"request_id"`
	Limit     *int   `json:"limit"`
}

type traceService struct {
	Service string         `json:"service"`
	Entries int            `json:"entries"`
	Levels  map[string]int `json:"levels"`
	First   string         `json:"first_timestamp,omitempty"`
	Last    string         `json:"last_timestamp,omitempty"`
}

type traceResult struct {
	RequestID    string         `json:"request_id"`
	MatchedTotal int64          `json:"matched_total"`
	Returned     int            `json:"returned"`
	Order        string         `json:"order"`
	Truncated    bool           `json:"truncated"`
	Services     []traceService `json:"services"`
	Entries      []entry        `json:"entries"`
	Note         string         `json:"note"`
}

func (e *Executor) getRequestTrace(ctx context.Context, userID int64, raw json.RawMessage) (output, error) {
	var a traceArgs
	if err := decodeArgs(raw, &a); err != nil {
		return output{}, err
	}
	id := strings.TrimSpace(a.RequestID)
	if id == "" {
		return output{}, invalid("request_id is required")
	}
	if !requestIDRe.MatchString(id) {
		return output{}, invalid("request_id must be 3 to 100 characters of letters, digits and . _ : -")
	}
	n, err := limit(a.Limit, defaultTraceEntries, MaxLimit)
	if err != nil {
		return output{}, err
	}
	f, err := logstore.Filter{Query: id}.Normalize()
	if err != nil {
		return output{}, err
	}
	page, err := e.store.SearchLogs(ctx, userID, f, logstore.PageRequest{Limit: n, Asc: true})
	if err != nil {
		return output{}, err
	}
	total, err := e.store.CountLogs(ctx, userID, f)
	if err != nil {
		return output{}, err
	}
	entries, ids := toEntries(page.Entries)
	res := traceResult{RequestID: id, MatchedTotal: total, Returned: len(entries), Order: "oldest first",
		Truncated: page.HasMore, Entries: entries, Services: traceServices(page.Entries),
		Note: "entries whose message or original line contains the request ID; the per-service breakdown covers the returned entries"}
	summary := fmt.Sprintf("%d entries in %d services", total, len(res.Services))
	return output{
		payload: res, summary: summary, logIDs: ids, truncated: page.HasMore, items: len(entries),
		shrink: func(keep int) (any, []int64) {
			r := res
			r.Entries, r.Returned, r.Truncated = entries[:keep], keep, true
			r.Services = traceServices(page.Entries[:keep])
			return r, ids[:keep]
		},
	}, nil
}

// traceServices summarizes rows per service, in order of first appearance.
func traceServices(rows []logstore.LogRow) []traceService {
	out := []traceService{}
	idx := map[string]int{}
	for _, r := range rows {
		name := clipName(r.Service)
		if name == "" {
			name = "(no service)"
		}
		i, ok := idx[name]
		if !ok {
			i = len(out)
			idx[name] = i
			out = append(out, traceService{Service: name, Levels: map[string]int{}, First: formatTime(r.Timestamp)})
		}
		s := &out[i]
		s.Entries++
		lvl := r.Level
		if lvl == "" {
			lvl = "unknown"
		}
		s.Levels[lvl]++
		if ts := formatTime(r.Timestamp); ts != "" {
			if s.First == "" {
				s.First = ts
			}
			s.Last = ts
		}
	}
	return out
}
