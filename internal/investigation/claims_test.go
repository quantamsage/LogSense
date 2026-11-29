package investigation

import (
	"context"
	"strings"
	"testing"

	"logsense/internal/ai"
)

// runAnswer runs one search for "timeout" (30 matches in the samples) and
// then answers with the text built from the first returned ID.
func runAnswer(t *testing.T, e *env, build func(id string) string) Outcome {
	t.Helper()
	p := &scripted{steps: []func(ai.Request) (ai.Response, error){
		toolUse("search_logs", `{"query":"timeout","limit":3}`, "get_error_frequency", `{"interval":"minute"}`),
		func(req ai.Request) (ai.Response, error) {
			return answer(build(firstID(t, lastToolResults(req)[0].Content)))(req)
		},
	}}
	return e.engine(p, 5).Run(context.Background(), e.userA, 1, "Why are payments timing out?", &memRecorder{})
}

func claimsByKind(o Outcome) map[string][]string {
	out := map[string][]string{}
	for _, c := range o.Meta.Claims {
		out[c.Kind] = append(out[c.Kind], c.Text)
	}
	return out
}

func TestClaimChecksPassGroundedAnswer(t *testing.T) {
	e := newEnv(t)
	o := runAnswer(t, e, func(id string) string {
		return "## Summary\n[Strongly supported] payment-service failed because database-service timed out.\n\n" +
			"## Observations\n- [Confirmed] 30 timeout entries matched the search [log:" + id + "].\n" +
			"- [Confirmed] Errors peaked at 2026-11-20 09:26 UTC [log:" + id + "].\n" +
			"- [Confirmed] The api-gateway returned HTTP 500 responses to clients [log:" + id + "].\n\n" +
			"## Likely root cause\n[Possible] Pool exhaustion in the database layer.\n\n## Confidence\nMedium - one chain of events."
	})
	if len(o.Meta.Claims) != 0 {
		t.Fatalf("grounded answer flagged: %+v", o.Meta.Claims)
	}
}

func TestClaimChecksFlagUngroundedStatements(t *testing.T) {
	e := newEnv(t)
	o := runAnswer(t, e, func(id string) string {
		return "## Summary\nThe inventory-service crashed and caused 4,711 errors.\n\n" +
			"## Observations\n- [Confirmed] The outage began at 2026-11-20 03:14 [log:" + id + "].\n" +
			"- [Confirmed] The cache was cold.\n" +
			"- [Confirmed] Retries failed [log:99999999].\n" +
			"- payment-service logged 30 timeouts; status 503 responses were not seen.\n\n" +
			"## Likely root cause\nThe inventory-service.\n\n## Confidence\nHigh - certain."
	})
	got := claimsByKind(o)
	if len(got[ClaimUnknownService]) != 1 || got[ClaimUnknownService][0] != "inventory-service" {
		t.Errorf("services %v", got[ClaimUnknownService])
	}
	if len(got[ClaimUnsupportedCount]) != 1 || got[ClaimUnsupportedCount][0] != "4,711 errors" {
		t.Errorf("counts %v", got[ClaimUnsupportedCount])
	}
	if len(got[ClaimUnmatchedTimestamp]) != 1 || got[ClaimUnmatchedTimestamp][0] != "2026-11-20 03:14" {
		t.Errorf("timestamps %v", got[ClaimUnmatchedTimestamp])
	}
	if len(got[ClaimConfirmedWithoutCitation]) != 2 || !strings.Contains(got[ClaimConfirmedWithoutCitation][0], "cache was cold") ||
		!strings.Contains(got[ClaimConfirmedWithoutCitation][1], "Retries failed") {
		t.Errorf("confirmed %v", got[ClaimConfirmedWithoutCitation])
	}
	if len(got[ClaimUnsupportedConfidence]) != 1 {
		t.Errorf("confidence %v", got[ClaimUnsupportedConfidence])
	}
	if !strings.Contains(strings.Join(o.Meta.Warnings, " "), "unverified claims") {
		t.Errorf("warnings %v", o.Meta.Warnings)
	}
	for _, c := range o.Meta.Claims {
		if c.Detail == "" {
			t.Errorf("claim without explanation: %+v", c)
		}
	}
}

func TestClaimChecksAreConservative(t *testing.T) {
	e := newEnv(t)
	// Names and numbers from the question, small tallies, HTTP codes and
	// service names that only appear inside log messages are not flagged.
	o := runAnswer(t, e, func(id string) string {
		return "## Summary\n- [Confirmed] 3 entries were returned and 2 of them mention payment-service [log:" + id + "].\n" +
			"- Status code 504 responses and HTTP 502 errors were not found.\n" +
			"## Confidence\nLow - little evidence."
	})
	if len(o.Meta.Claims) != 0 {
		t.Fatalf("flagged: %+v", o.Meta.Claims)
	}
	// Medium confidence is fine when the root cause is stated as insufficient.
	o = runAnswer(t, e, func(string) string {
		return "## Likely root cause\nInsufficient evidence to name a cause.\n\n## Confidence\nMedium - the symptoms are clear."
	})
	if len(o.Meta.Claims) != 0 {
		t.Fatalf("insufficient-evidence answer flagged: %+v", o.Meta.Claims)
	}
}
