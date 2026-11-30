package incident

import (
	"strings"
	"testing"
	"time"

	"logsense/internal/logstore"
)

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

func testGrounding() Grounding {
	return NewGrounding(map[int64]logstore.LogRow{
		11: {ID: 11, Timestamp: ts("2026-11-20T09:14:03.120Z"), Level: "WARN", Service: "database", Message: "pool 95% used"},
		12: {ID: 12, Timestamp: ts("2026-11-20T09:20:00Z"), Level: "ERROR", Service: "payment-service", Message: "db timeout"},
		13: {ID: 13, Timestamp: ts("2026-11-20T09:31:10Z"), Level: "ERROR", Service: "api-gateway", Message: "HTTP 500"},
	}, []string{"api-gateway", "database", "payment-service"})
}

func hasWarning(ws []string, sub string) bool {
	for _, w := range ws {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

func TestValidateKeepsGroundedReport(t *testing.T) {
	r := Report{
		Title:            "  Payment   outage\n",
		ExecutiveSummary: "Pool exhaustion [log:11] caused timeouts [log:12].",
		AffectedServices: []AffectedService{{Name: "Payment-Service", Impact: "timeouts"}, {Name: "api-gateway", Impact: "500s"}},
		TimePeriod:       TimePeriod{Start: "2026-11-20T09:14:00Z", End: "2026-11-20T09:31:00Z", Description: "morning"},
		LogEvidence:      []LogEvidence{{LogID: 11, Description: "pool"}, {LogID: 12, Description: ""}, {LogID: 12, Description: "dup"}},
		ErrorPatterns:    []ErrorPattern{{Pattern: "db timeout", Services: []string{"payment-service"}, Description: "repeated"}},
		RootCause:        RootCause{Summary: "pool", EvidenceLevel: LevelStrong, EvidenceLogIDs: []int64{11, 12}, Reasoning: "chain"},
		Impact:           Impact{Operational: "payments failed", Business: "lost sales likely"},
		Remediation:      []Remediation{{Step: "raise pool", Priority: PriorityImmediate}, {Step: "alert", Priority: "whenever"}},
		Confidence:       ConfidenceHigh,
	}
	got, warnings := Validate(r, testGrounding(), 7)
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %q", warnings)
	}
	if got.Title != "Payment outage" || got.AffectedServices[0].Name != "payment-service" || len(got.LogEvidence) != 2 ||
		got.LogEvidence[1].Description != "db timeout" || got.Remediation[1].Priority != PriorityShortTerm ||
		got.Confidence != ConfidenceHigh || got.RootCause.EvidenceLevel != LevelStrong {
		t.Fatalf("got %+v", got)
	}
	// A minute of slack: 09:14:00 is before the first entry (09:14:03.12) but kept.
	if got.TimePeriod.Start != "2026-11-20T09:14:00Z" || got.TimePeriod.End != "2026-11-20T09:31:00Z" {
		t.Fatalf("period %+v", got.TimePeriod)
	}
}

func TestValidateRemovesAndFlagsUngroundedContent(t *testing.T) {
	r := Report{
		Title:            "",
		ExecutiveSummary: "The cache [log:999] failed.",
		AffectedServices: []AffectedService{{Name: "cache-service"}, {Name: "database"}},
		TimePeriod:       TimePeriod{Start: "2026-11-19T00:00:00Z", End: "2026-11-21T00:00:00Z"},
		LogEvidence:      []LogEvidence{{LogID: 999, Description: "invented"}, {LogID: 13, Description: "500"}},
		ErrorPatterns:    []ErrorPattern{{Pattern: "boom", Services: []string{"ghost-svc", "api-gateway"}}},
		RootCause:        RootCause{Summary: "cache", EvidenceLevel: LevelConfirmed, EvidenceLogIDs: []int64{999}},
		Confidence:       ConfidenceHigh,
	}
	got, w := Validate(r, testGrounding(), 7)
	checks := map[string]bool{
		"default title":           got.Title == "Incident report for investigation #7" && hasWarning(w, "default title"),
		"unknown service removed": len(got.AffectedServices) == 1 && got.AffectedServices[0].Name == "database" && hasWarning(w, `"cache-service"`),
		"unknown log removed":     len(got.LogEvidence) == 1 && got.LogEvidence[0].LogID == 13 && hasWarning(w, "Removed log 999 from the evidence"),
		"pattern service removed": len(got.ErrorPatterns[0].Services) == 1 && hasWarning(w, `"ghost-svc"`),
		"root cause downgraded":   got.RootCause.EvidenceLevel == LevelPossible && len(got.RootCause.EvidenceLogIDs) == 0 && hasWarning(w, "shown as Possible"),
		"period clamped":          got.TimePeriod.Start == "2026-11-20T09:14:03Z" && got.TimePeriod.End == "2026-11-20T09:31:10Z" && hasWarning(w, "outside the evidence time range"),
		"confidence lowered":      got.Confidence == ConfidenceMedium && hasWarning(w, "shown as Medium"),
		"text reference flagged":  hasWarning(w, "mentions log 999"),
		"no remediation":          hasWarning(w, "no remediation"),
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("%s: report %+v warnings %q", name, got, w)
		}
	}
}

func TestValidateTimePeriodEdgeCases(t *testing.T) {
	g := testGrounding()
	for name, p := range map[string]TimePeriod{
		"missing":  {},
		"garbage":  {Start: "yesterday", End: "today"},
		"reversed": {Start: "2026-11-20T09:30:00Z", End: "2026-11-20T09:15:00Z"},
	} {
		got, w := Validate(Report{TimePeriod: p}, g, 1)
		if got.TimePeriod.Start != "2026-11-20T09:14:03Z" || got.TimePeriod.End != "2026-11-20T09:31:10Z" || !hasWarning(w, "set to the time range of the evidence") {
			t.Errorf("%s: %+v %q", name, got.TimePeriod, w)
		}
	}
	// Without dated evidence the period cannot be checked, so it is dropped.
	got, w := Validate(Report{TimePeriod: TimePeriod{Start: "2026-11-20T09:30:00Z", End: "2026-11-20T09:40:00Z"}},
		NewGrounding(map[int64]logstore.LogRow{1: {ID: 1}}, nil), 1)
	if got.TimePeriod.Start != "" || !hasWarning(w, "could not be checked") {
		t.Fatalf("%+v %q", got.TimePeriod, w)
	}
}

func TestValidateCleansText(t *testing.T) {
	long := strings.Repeat("x", 5000)
	got, _ := Validate(Report{Title: "a\x00b\x1b[31m", ExecutiveSummary: long}, testGrounding(), 1)
	if got.Title != "ab[31m" || len([]rune(got.ExecutiveSummary)) != maxLongText+1 {
		t.Fatalf("title %q summary %d", got.Title, len(got.ExecutiveSummary))
	}
}
