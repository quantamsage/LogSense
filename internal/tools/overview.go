package tools

import (
	"context"
	"encoding/json"

	"logsense/internal/logstore"
)

// overviewServices caps the services listed in the dataset overview.
const overviewServices = 20

type overview struct {
	FirstTimestamp string           `json:"first_timestamp,omitempty"`
	LastTimestamp  string           `json:"last_timestamp,omitempty"`
	TotalEntries   int64            `json:"total_entries"`
	Undated        int64            `json:"entries_without_timestamp"`
	ByLevel        map[string]int64 `json:"by_level"`
	ErrorServices  []serviceStat    `json:"services_by_error_count"`
	Services       []string         `json:"services"`
	ServicesCapped bool             `json:"services_truncated,omitempty"`
}

type serviceStat struct {
	Service string `json:"service"`
	Errors  int64  `json:"errors"`
	Total   int64  `json:"total_entries"`
}

// Overview summarizes the user's data (time span, level counts, services) so
// the model starts an investigation knowing what exists. Like every tool
// result it is untrusted data: service names come from uploaded logs.
func (e *Executor) Overview(ctx context.Context, userID int64) (json.RawMessage, error) {
	ov := overview{ByLevel: map[string]int64{}}
	first, last, ok, err := e.store.DataSpan(ctx, userID)
	if err != nil {
		return nil, err
	}
	if ok {
		ov.FirstTimestamp, ov.LastTimestamp = formatTime(first), formatTime(last)
	}
	c, err := e.store.CountByLevel(ctx, userID, logstore.Filter{})
	if err != nil {
		return nil, err
	}
	ov.TotalEntries, ov.Undated = c.Total, c.Undated
	for lvl, n := range map[string]int64{"DEBUG": c.Debug, "INFO": c.Info, "WARN": c.Warn, "ERROR": c.Error, "FATAL": c.Fatal, "unknown": c.Unknown} {
		ov.ByLevel[lvl] = n
	}
	top, err := e.store.TopErrorServices(ctx, userID, logstore.Filter{}, overviewServices)
	if err != nil {
		return nil, err
	}
	ov.ErrorServices = []serviceStat{}
	for _, s := range top {
		name := clipName(s.Service)
		if name == "" {
			name = "(no service)"
		}
		ov.ErrorServices = append(ov.ErrorServices, serviceStat{Service: name, Errors: s.Errors, Total: s.Total})
	}
	names, err := e.store.Services(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(names) > 50 {
		names, ov.ServicesCapped = names[:50], true
	}
	ov.Services = make([]string, 0, len(names))
	for _, n := range names {
		ov.Services = append(ov.Services, clipName(n))
	}
	return json.Marshal(ov)
}

// KnownServices returns the user's distinct service names.
func (e *Executor) KnownServices(ctx context.Context, userID int64) ([]string, error) {
	return e.store.Services(ctx, userID)
}

// maxOwnedLookup caps how many IDs OwnedLogIDs checks.
const maxOwnedLookup = 500

// OwnedLogIDs reports which of ids are existing log entries owned by userID
// (at most the first 500 IDs are checked, in one batched query).
func (e *Executor) OwnedLogIDs(ctx context.Context, userID int64, ids []int64) (map[int64]bool, error) {
	if len(ids) > maxOwnedLookup {
		ids = ids[:maxOwnedLookup]
	}
	entries, err := e.store.EntriesByID(ctx, userID, ids)
	if err != nil {
		return nil, err
	}
	owned := make(map[int64]bool, len(entries))
	for id := range entries {
		owned[id] = true
	}
	return owned, nil
}
