package investigation

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Section keys of the required final answer structure, in order.
var requiredSections = []struct{ Key, Title string }{
	{"summary", "Summary"},
	{"observations", "Observations"},
	{"evidence", "Evidence"},
	{"root_cause", "Likely root cause"},
	{"confidence", "Confidence"},
	{"actions", "Recommended actions"},
}

// sectionAliases maps normalized headings to section keys.
var sectionAliases = map[string]string{
	"summary": "summary", "summary of the problem": "summary", "problem summary": "summary",
	"observations": "observations", "relevant observations": "observations", "observed facts": "observations",
	"evidence": "evidence", "supporting evidence": "evidence", "supporting log evidence": "evidence", "log evidence": "evidence",
	"likely root cause": "root_cause", "root cause": "root_cause", "probable root cause": "root_cause", "likely cause": "root_cause",
	"confidence": "confidence", "confidence level": "confidence",
	"recommended actions": "actions", "recommendations": "actions", "next steps": "actions", "recommended next steps": "actions",
}

// Section is one part of the final analysis.
type Section struct {
	Key   string // "" for unrecognized headings and text before the first heading
	Title string
	Body  string
}

var headingRe = regexp.MustCompile(`^\s{0,3}(?:#{1,4}\s*(.+?)\s*#*|\*\*(.+?)\*\*:?)\s*$`)

// ParseSections splits an analysis into sections by Markdown headings (or
// whole-line bold labels).
func ParseSections(text string) []Section {
	var out []Section
	cur := Section{}
	flush := func() {
		cur.Body = strings.TrimSpace(cur.Body)
		if cur.Body != "" || cur.Title != "" {
			out = append(out, cur)
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if m := headingRe.FindStringSubmatch(line); m != nil {
			title := m[1]
			if title == "" {
				title = m[2]
			}
			flush()
			title = strings.TrimSpace(strings.TrimRight(title, ":"))
			cur = Section{Title: title, Key: sectionAliases[normalizeHeading(title)]}
			continue
		}
		cur.Body += line + "\n"
	}
	flush()
	return out
}

func normalizeHeading(s string) string {
	s = strings.ToLower(strings.Trim(s, " *_:#"))
	if i := strings.IndexAny(s, "(["); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	return strings.Join(strings.Fields(s), " ")
}

// Citation patterns: the requested [log:123] form, and common variants the
// model might still use (log #123, log entry #123, log_id=123), so that an
// invented ID cannot slip past verification by using another notation.
var citationRes = []*regexp.Regexp{
	regexp.MustCompile(`\[log:\s*(\d{1,18})\]`),
	regexp.MustCompile(`(?i)\blog(?:\s+entry)?(?:\s+id)?\s*#\s*(\d{1,18})\b`),
	regexp.MustCompile(`(?i)\blog_id\s*[=:]\s*(\d{1,18})\b`),
}

// maxCitations bounds how many distinct IDs are verified.
const maxCitations = 100

// CitedLogIDs returns the distinct log IDs cited in text, in first-seen order.
func CitedLogIDs(text string) []int64 {
	type hit struct {
		pos int
		id  int64
	}
	var hits []hit
	for _, re := range citationRes {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			id, err := strconv.ParseInt(text[m[2]:m[3]], 10, 64)
			if err == nil && id > 0 {
				hits = append(hits, hit{m[0], id})
			}
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].pos < hits[j].pos })
	seen := map[int64]bool{}
	var out []int64
	for _, h := range hits {
		if !seen[h.id] && len(out) < maxCitations {
			seen[h.id] = true
			out = append(out, h.id)
		}
	}
	return out
}

// Evidence levels the analysis labels its statements with.
const (
	LevelConfirmed    = "confirmed"
	LevelStrong       = "strongly_supported"
	LevelPossible     = "possible"
	LevelInsufficient = "insufficiently_supported"
)

// EvidenceLevelRe matches an evidence-level label such as [Confirmed] or
// [Strongly supported] (case-insensitive, a few close variants accepted).
var EvidenceLevelRe = regexp.MustCompile(`(?i)\[\s*(confirmed(?: observation)?|strongly[ -]supported(?: explanation)?|possible(?: explanation)?|insufficiently[ -]supported(?: hypothesis)?|insufficient evidence)\s*\]`)

// EvidenceLevel normalizes a matched label to one of the Level constants and
// returns its display name.
func EvidenceLevel(label string) (key, name string) {
	l := strings.ToLower(label)
	switch {
	case strings.Contains(l, "confirmed"):
		return LevelConfirmed, "Confirmed"
	case strings.Contains(l, "strongly"):
		return LevelStrong, "Strongly supported"
	case strings.Contains(l, "possible"):
		return LevelPossible, "Possible"
	default:
		return LevelInsufficient, "Insufficiently supported"
	}
}

// countEvidenceLevels counts the labels used in text.
func countEvidenceLevels(text string) map[string]int {
	out := map[string]int{}
	for _, m := range EvidenceLevelRe.FindAllStringSubmatch(text, -1) {
		k, _ := EvidenceLevel(m[1])
		out[k]++
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// confidenceRe finds the stated confidence level.
var confidenceRe = regexp.MustCompile(`(?i)\b(high|medium|moderate|low)\b`)

// checkAnalysis verifies the final answer: every cited ID must have been
// returned by a tool in this investigation (verified); IDs the user owns but
// that were never retrieved, and IDs that do not exist for this user, are
// flagged. It also records missing sections and the confidence level.
func (r *run) checkAnalysis(ctx context.Context, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	ids := CitedLogIDs(text)
	var unretrieved []int64
	for _, id := range ids {
		if !r.retrieved[id] {
			unretrieved = append(unretrieved, id)
		}
	}
	owned := map[int64]bool{}
	if len(unretrieved) > 0 {
		var err error
		if owned, err = r.e.tools.OwnedLogIDs(ctx, r.userID, unretrieved); err != nil {
			r.e.cfg.Logger.Warn("verify citations", "investigation", r.invID, "err", err)
			owned = map[int64]bool{} // treat as unknown rather than trusting them
		}
	}
	var notRetrieved, unknown int
	for _, id := range ids {
		c := Citation{LogID: id, Status: CitationVerified}
		switch {
		case r.retrieved[id]:
		case owned[id]:
			c.Status = CitationNotRetrieved
			notRetrieved++
		default:
			c.Status = CitationUnknown
			unknown++
		}
		r.meta.Citations = append(r.meta.Citations, c)
	}

	present := map[string]bool{}
	sections := ParseSections(text)
	for _, s := range sections {
		if s.Key != "" {
			present[s.Key] = true
		}
		if s.Key == "confidence" {
			if m := confidenceRe.FindStringSubmatch(s.Body); m != nil {
				level := strings.ToLower(m[1])
				if level == "moderate" {
					level = "medium"
				}
				r.meta.Confidence = level
			}
		}
	}
	for _, s := range requiredSections {
		if !present[s.Key] {
			r.meta.MissingSections = append(r.meta.MissingSections, s.Title)
		}
	}
	r.meta.EvidenceLevels = countEvidenceLevels(text)

	if len(ids) == 0 {
		r.meta.Warnings = append(r.meta.Warnings, "The analysis cites no log entries, so its conclusions are not linked to evidence.")
	}
	if unknown > 0 {
		r.meta.Warnings = append(r.meta.Warnings, fmt.Sprintf("%d cited log ID(s) do not exist in your logs; treat the statements citing them as unverified.", unknown))
	}
	if notRetrieved > 0 {
		r.meta.Warnings = append(r.meta.Warnings, fmt.Sprintf("%d cited log ID(s) exist but were not retrieved during this investigation, so the model did not see them.", notRetrieved))
	}
	if len(r.meta.MissingSections) > 0 {
		r.meta.Warnings = append(r.meta.Warnings, "The analysis is missing required sections: "+strings.Join(r.meta.MissingSections, ", ")+".")
	}
	if len(r.meta.EvidenceLevels) == 0 && (present["observations"] || present["root_cause"]) {
		r.meta.Warnings = append(r.meta.Warnings, "The analysis does not label its statements with evidence levels (confirmed, strongly supported, possible, insufficiently supported), so read its conclusions with care.")
	}
	r.checkClaims(ctx, text, sections, r.meta.Verified())
}
