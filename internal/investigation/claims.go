package investigation

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Claim kinds flagged by the deterministic checks.
const (
	// ClaimUnknownService: a service-like name that is neither one of the
	// user's services nor mentioned in anything the model retrieved.
	ClaimUnknownService = "unknown_service"
	// ClaimUnsupportedCount: a count of 10 or more errors, events, requests
	// etc. that appears in no tool result.
	ClaimUnsupportedCount = "unsupported_count"
	// ClaimUnmatchedTimestamp: a date and time (to the minute) that matches
	// nothing retrieved.
	ClaimUnmatchedTimestamp = "unmatched_timestamp"
	// ClaimConfirmedWithoutCitation: a statement labelled [Confirmed] that
	// cites no verified log entry.
	ClaimConfirmedWithoutCitation = "confirmed_without_citation"
	// ClaimUnsupportedConfidence: High confidence with fewer than two
	// verified citations, or Medium confidence in a root cause with none.
	ClaimUnsupportedConfidence = "unsupported_confidence"
)

// Claim is a statement in the analysis that the server could not match to
// the retrieved evidence. The checks are deliberately conservative: they
// flag only what is clearly absent from the data, so a flag means "check
// this", and no flag does not prove a statement true.
type Claim struct {
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Detail string `json:"detail"`
}

const (
	maxClaimsPerKind = 10
	// maxCorpusBytes bounds the text kept for claim checks.
	maxCorpusBytes = 4 << 20
	// minCheckedCount: smaller counts are often tallied by the model from a
	// returned list, so they are not checked.
	minCheckedCount = 10
)

var (
	// serviceNameRe matches names shaped like services: hyphenated or
	// underscored words ending in a service-like suffix.
	serviceNameRe = regexp.MustCompile(`(?i)\b[a-z][a-z0-9]*(?:[-_][a-z0-9]+)*[-_](?:service|svc|api|gateway|worker|server|db|database|queue|cache|proxy)\b`)
	// countRe matches "<number> [up to two words] <unit>".
	countRe = regexp.MustCompile(`(?i)\b(\d{1,3}(?:,\d{3})+|\d+)\s+(?:[a-z0-9/._-]+\s+){0,2}?(errors?|failures?|occurrences?|matches|entries|events|warnings?|requests?|timeouts?|exceptions?|times|retries|attempts|crashes|responses)\b`)
	// timestampRe matches an ISO-like date and time to the minute.
	timestampRe = regexp.MustCompile(`\b(\d{4}-\d{2}-\d{2})[T ](\d{2}:\d{2})`)
	numberRe    = regexp.MustCompile(`\d+`)
)

// addCorpus records text the model was given, for claim checks.
func (r *run) addCorpus(s string) {
	if r.corpus.Len()+len(s) > maxCorpusBytes {
		return
	}
	r.corpus.WriteString(strings.ToLower(s))
	r.corpus.WriteByte('\n')
}

// checkClaims flags statements that are not backed by what the model
// retrieved. verified is the number of verified citations.
func (r *run) checkClaims(ctx context.Context, text string, sections []Section, verified map[int64]bool) {
	corpus := r.corpus.String()
	add := func(kind, txt, detail string) {
		n := 0
		for _, c := range r.meta.Claims {
			if c.Kind == kind {
				n++
				if c.Text == txt {
					return
				}
			}
		}
		if n < maxClaimsPerKind {
			r.meta.Claims = append(r.meta.Claims, Claim{Kind: kind, Text: txt, Detail: detail})
		}
	}

	// Service names.
	if services, err := r.e.tools.KnownServices(ctx, r.userID); err != nil {
		r.e.cfg.Logger.Warn("claim check: services", "investigation", r.invID, "err", err)
	} else {
		known := map[string]bool{}
		for _, s := range services {
			known[strings.ToLower(s)] = true
		}
		for _, name := range serviceNameRe.FindAllString(text, -1) {
			l := strings.ToLower(name)
			if !known[l] && !strings.Contains(corpus, l) {
				add(ClaimUnknownService, name, fmt.Sprintf("No service named %q exists in your logs, and no retrieved entry mentions it.", name))
			}
		}
	}

	// Counts.
	numbers := map[string]bool{}
	for _, n := range numberRe.FindAllString(corpus, -1) {
		numbers[strings.TrimLeft(n, "0")] = true
	}
	for _, m := range countRe.FindAllStringSubmatchIndex(text, -1) {
		raw := text[m[2]:m[3]]
		digits := strings.ReplaceAll(raw, ",", "")
		n, err := strconv.Atoi(digits)
		if err != nil || n < minCheckedCount {
			continue
		}
		// "HTTP 500 errors", "status 503 responses": a code, not a count.
		before := strings.ToLower(text[max(0, m[0]-8):m[0]])
		if strings.Contains(before, "http") || strings.Contains(before, "status") || strings.Contains(before, "code") {
			continue
		}
		if !numbers[strings.TrimLeft(digits, "0")] {
			phrase := text[m[0]:m[1]]
			add(ClaimUnsupportedCount, phrase, fmt.Sprintf("The number %s does not appear in any tool result of this investigation; it may be derived or invented.", raw))
		}
	}

	// Timestamps.
	for _, m := range timestampRe.FindAllStringSubmatch(text, -1) {
		key := m[1] + "t" + m[2]
		if !strings.Contains(corpus, key) {
			add(ClaimUnmatchedTimestamp, m[0], "No retrieved entry or tool result has this date and time (to the minute).")
		}
	}

	// [Confirmed] statements must cite a verified entry on the same line.
	for _, line := range strings.Split(text, "\n") {
		if loc := EvidenceLevelRe.FindStringSubmatchIndex(line); loc != nil {
			if key, _ := EvidenceLevel(line[loc[2]:loc[3]]); key != LevelConfirmed {
				continue
			}
			ok := false
			for _, id := range CitedLogIDs(line) {
				if verified[id] {
					ok = true
					break
				}
			}
			if !ok {
				add(ClaimConfirmedWithoutCitation, clipText(strings.TrimSpace(line), 200),
					"Marked as confirmed, but it cites no log entry that was retrieved in this investigation.")
			}
		}
	}

	// Confidence must match the evidence.
	insufficient := false
	for _, s := range sections {
		if s.Key == "root_cause" && strings.Contains(strings.ToLower(s.Body), "insufficient evidence") {
			insufficient = true
		}
	}
	switch {
	case r.meta.Confidence == "high" && len(verified) < 2:
		add(ClaimUnsupportedConfidence, "Confidence: High",
			fmt.Sprintf("High confidence is stated, but only %d verified log entr%s cited.", len(verified), plural(len(verified), "y is", "ies are")))
	case r.meta.Confidence == "medium" && len(verified) == 0 && !insufficient:
		add(ClaimUnsupportedConfidence, "Confidence: Medium",
			"A root cause is given with medium confidence, but no verified log entry is cited.")
	}

	if len(r.meta.Claims) > 0 {
		r.meta.Warnings = append(r.meta.Warnings, fmt.Sprintf("%d statement%s could not be matched to the retrieved logs and %s marked as unverified claims below.",
			len(r.meta.Claims), plural(len(r.meta.Claims), "", "s"), plural(len(r.meta.Claims), "is", "are")))
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
