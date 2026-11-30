package incident

import (
	"strings"
	"testing"
	"time"
)

func TestMarkdownEscapesAndHasEverySection(t *testing.T) {
	st := Stored{ID: 4, InvestigationID: 9, Question: "Why <500s>?", Model: "fake/m", CreatedAt: time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC),
		Title:    "Pay <script>alert(1)</script> outage",
		Warnings: []string{"Removed log 7"},
		Report: Report{
			Title:            "Pay <script>alert(1)</script> outage",
			ExecutiveSummary: "Line one.\n# Fake heading\n- fake item",
			AffectedServices: []AffectedService{{Name: "payment-service", Impact: "timeouts\nsecond line"}},
			TimePeriod:       TimePeriod{Start: "2026-11-20T09:14:03Z", End: "2026-11-20T09:31:10Z"},
			LogEvidence:      []LogEvidence{{LogID: 11, Description: "pool <b>warning</b>"}},
			ErrorPatterns:    []ErrorPattern{{Pattern: "db `timeout`", Services: []string{"payment-service"}}},
			RootCause:        RootCause{Summary: "pool", EvidenceLevel: LevelStrong, EvidenceLogIDs: []int64{11}},
			Remediation:      []Remediation{{Step: "raise pool", Priority: PriorityImmediate}},
			Confidence:       ConfidenceMedium,
		}}
	md := Markdown(st)
	for _, want := range []string{"# Pay &lt;script&gt;alert(1)&lt;/script&gt; outage", "## Executive summary", "## Affected services",
		"## Incident time period", "## Relevant log evidence", "- log 11: pool &lt;b&gt;warning&lt;/b&gt;", "## Error patterns",
		"`db 'timeout'`", "## Likely root cause", "Evidence level: Strongly supported", "Supporting entries: log 11",
		"## Operational and business impact", "## Recommended remediation", "1. [Immediate] raise pool",
		"## Validation warnings", `\# Fake heading`, `\- fake item`, "timeouts second line"} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q in\n%s", want, md)
		}
	}
	if strings.Contains(md, "<script>") || strings.Contains(md, "\n# Fake") {
		t.Fatalf("unescaped content:\n%s", md)
	}
	if got := Filename(st, "md"); got != "incident-report-4-pay-script-alert-1-script-outage.md" {
		t.Fatalf("filename %q", got)
	}
	if got := Filename(Stored{ID: 5, Title: `../../etc/passwd"; x=`}, "json"); got != "incident-report-5-etc-passwd-x.json" {
		t.Fatalf("filename %q", got)
	}
}
