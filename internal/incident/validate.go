package incident

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"logsense/internal/logstore"
)

// Grounding is what a report may refer to: the log entries retrieved by the
// investigation's tools that still exist, the user's service names and the
// time range those entries span.
type Grounding struct {
	// Evidence holds the verified entries by ID.
	Evidence map[int64]logstore.LogRow
	// Services are the user's service names.
	Services []string
	// First and Last are the earliest and latest evidence timestamps (zero
	// when no evidence entry has a timestamp).
	First, Last time.Time
}

// NewGrounding builds a Grounding from verified entries and service names.
func NewGrounding(evidence map[int64]logstore.LogRow, services []string) Grounding {
	g := Grounding{Evidence: evidence, Services: services}
	for _, e := range evidence {
		if e.Timestamp.IsZero() {
			continue
		}
		if g.First.IsZero() || e.Timestamp.Before(g.First) {
			g.First = e.Timestamp
		}
		if e.Timestamp.After(g.Last) {
			g.Last = e.Timestamp
		}
	}
	return g
}

// Size limits applied to the model's report (characters / items).
const (
	maxTitle        = 200
	maxLongText     = 4000
	maxShortText    = 600
	maxListItems    = 20
	maxServiceName  = 200
	maxPatternItems = 15
)

var logRefRe = regexp.MustCompile(`\[log:\s*(\d{1,18})\]`)

// Validate checks a model-written report against the grounding and returns
// the cleaned report plus a warning for everything it changed.
//
// Policy (see README, "Incident reports"): fields that would show or link
// ungrounded data are corrected, not just flagged —
//   - log IDs in the evidence list and root cause that were not retrieved in
//     the investigation are removed;
//   - affected services (and services of error patterns) that do not exist
//     in the user's logs are removed;
//   - a time period outside the evidence time range is clamped to it, and a
//     missing or unreadable one is replaced by it;
//   - a Confirmed or Strongly supported root cause without verified evidence
//     is downgraded to Possible, and High confidence with fewer than two
//     verified evidence entries to Medium.
//
// Free text cannot be corrected mechanically: [log:N] references in it to
// entries that were not retrieved are only flagged (and the page shows them
// as unknown, without a link).
func Validate(r Report, g Grounding, investigationID int64) (Report, []string) {
	v := validator{g: g}
	r.Title = oneLine(r.Title, maxTitle)
	if r.Title == "" {
		r.Title = fmt.Sprintf("Incident report for investigation #%d", investigationID)
		v.warn("The model did not provide a title; a default title was used.")
	}
	r.ExecutiveSummary = cleanText(r.ExecutiveSummary, maxLongText)
	if r.ExecutiveSummary == "" {
		v.warn("The executive summary is empty.")
	}
	r.AffectedServices = v.services(r.AffectedServices)
	r.LogEvidence = v.evidence(r.LogEvidence)
	r.ErrorPatterns = v.patterns(r.ErrorPatterns)
	r.RootCause = v.rootCause(r.RootCause)
	r.TimePeriod = v.period(r.TimePeriod)
	r.Impact.Operational = cleanText(r.Impact.Operational, maxLongText)
	r.Impact.Business = cleanText(r.Impact.Business, maxLongText)
	r.Remediation = v.remediation(r.Remediation)
	r.Confidence = v.confidence(r)
	v.textReferences(r)
	return r, v.warnings
}

type validator struct {
	g        Grounding
	warnings []string
}

func (v *validator) warn(format string, args ...any) {
	v.warnings = append(v.warnings, fmt.Sprintf(format, args...))
}

// service returns the user's spelling of name (case-insensitive match).
func (v *validator) service(name string) (string, bool) {
	for _, s := range v.g.Services {
		if strings.EqualFold(s, name) {
			return s, true
		}
	}
	return "", false
}

func (v *validator) services(in []AffectedService) []AffectedService {
	out := []AffectedService{}
	seen := map[string]bool{}
	for _, s := range in {
		name := oneLine(s.Name, maxServiceName)
		if name == "" {
			continue
		}
		canon, ok := v.service(name)
		if !ok {
			v.warn("Removed affected service %q: there is no such service in your logs.", name)
			continue
		}
		if seen[canon] {
			continue
		}
		if len(out) == maxListItems {
			v.warn("Only the first %d affected services are kept.", maxListItems)
			break
		}
		seen[canon] = true
		out = append(out, AffectedService{Name: canon, Impact: cleanText(s.Impact, maxShortText)})
	}
	return out
}

func (v *validator) evidence(in []LogEvidence) []LogEvidence {
	out := []LogEvidence{}
	seen := map[int64]bool{}
	for _, e := range in {
		entry, ok := v.g.Evidence[e.LogID]
		if !ok {
			v.warn("Removed log %d from the evidence: it was not retrieved during this investigation.", e.LogID)
			continue
		}
		if seen[e.LogID] {
			continue
		}
		if len(out) == maxListItems {
			v.warn("Only the first %d evidence entries are kept.", maxListItems)
			break
		}
		seen[e.LogID] = true
		desc := oneLine(e.Description, maxShortText)
		if desc == "" {
			desc = oneLine(entry.Message, 200)
		}
		out = append(out, LogEvidence{LogID: e.LogID, Description: desc})
	}
	if len(out) == 0 && len(v.g.Evidence) > 0 {
		v.warn("The report cites no verified log entries.")
	}
	return out
}

func (v *validator) patterns(in []ErrorPattern) []ErrorPattern {
	out := []ErrorPattern{}
	for _, p := range in {
		pat := oneLine(p.Pattern, maxShortText)
		if pat == "" {
			continue
		}
		if len(out) == maxPatternItems {
			v.warn("Only the first %d error patterns are kept.", maxPatternItems)
			break
		}
		var svcs []string
		for _, s := range p.Services {
			canon, ok := v.service(oneLine(s, maxServiceName))
			if !ok {
				v.warn("Removed service %q from error pattern %q: there is no such service in your logs.", oneLine(s, 80), oneLine(pat, 80))
				continue
			}
			if !containsString(svcs, canon) {
				svcs = append(svcs, canon)
			}
		}
		if svcs == nil {
			svcs = []string{}
		}
		out = append(out, ErrorPattern{Pattern: pat, Services: svcs, Description: cleanText(p.Description, maxShortText)})
	}
	return out
}

func (v *validator) rootCause(rc RootCause) RootCause {
	rc.Summary = cleanText(rc.Summary, maxLongText)
	rc.Reasoning = cleanText(rc.Reasoning, maxLongText)
	switch rc.EvidenceLevel {
	case LevelConfirmed, LevelStrong, LevelPossible, LevelInsufficient:
	default:
		v.warn("The root cause had no valid evidence level; it is marked Insufficiently supported.")
		rc.EvidenceLevel = LevelInsufficient
	}
	ids := []int64{}
	for _, id := range rc.EvidenceLogIDs {
		if _, ok := v.g.Evidence[id]; !ok {
			v.warn("Removed log %d from the root cause evidence: it was not retrieved during this investigation.", id)
			continue
		}
		if !containsInt(ids, id) && len(ids) < maxListItems {
			ids = append(ids, id)
		}
	}
	rc.EvidenceLogIDs = ids
	if (rc.EvidenceLevel == LevelConfirmed || rc.EvidenceLevel == LevelStrong) && len(ids) == 0 {
		v.warn("The root cause was labelled %s without verified supporting entries; it is shown as Possible.", LevelName(rc.EvidenceLevel))
		rc.EvidenceLevel = LevelPossible
	}
	return rc
}

// period checks the time period against the evidence range. A minute of
// slack on each side allows for times written without seconds.
func (v *validator) period(p TimePeriod) TimePeriod {
	p.Description = cleanText(p.Description, maxShortText)
	first, last := v.g.First, v.g.Last
	format := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	if first.IsZero() {
		if p.Start != "" || p.End != "" {
			v.warn("The time period could not be checked because no evidence entry has a timestamp; it was removed.")
		}
		p.Start, p.End = "", ""
		return p
	}
	lo, hi := first.Truncate(time.Minute), last.Truncate(time.Minute).Add(time.Minute)
	start, end := p.StartTime(), p.EndTime()
	if start.IsZero() || end.IsZero() || end.Before(start) {
		v.warn("The time period was missing or invalid; it was set to the time range of the evidence.")
		p.Start, p.End = format(first), format(last)
		return p
	}
	if start.Before(lo) || start.After(hi) {
		v.warn("The start time %s is outside the evidence time range; it was set to %s.", format(start), format(first))
		start = first
	}
	if end.After(hi) || end.Before(lo) {
		v.warn("The end time %s is outside the evidence time range; it was set to %s.", format(end), format(last))
		end = last
	}
	if end.Before(start) {
		start, end = first, last
	}
	p.Start, p.End = format(start), format(end)
	return p
}

func (v *validator) remediation(in []Remediation) []Remediation {
	out := []Remediation{}
	for _, s := range in {
		step := cleanText(s.Step, maxShortText)
		if step == "" {
			continue
		}
		if len(out) == maxListItems {
			v.warn("Only the first %d remediation steps are kept.", maxListItems)
			break
		}
		switch s.Priority {
		case PriorityImmediate, PriorityShortTerm, PriorityLongTerm:
		default:
			s.Priority = PriorityShortTerm
		}
		out = append(out, Remediation{Step: step, Priority: s.Priority})
	}
	if len(out) == 0 {
		v.warn("The report has no remediation steps.")
	}
	return out
}

func (v *validator) confidence(r Report) string {
	c := r.Confidence
	switch c {
	case ConfidenceHigh, ConfidenceMedium, ConfidenceLow:
	default:
		v.warn("The report had no valid confidence level; it is shown as Low.")
		return ConfidenceLow
	}
	if c == ConfidenceHigh && len(r.LogEvidence) < 2 {
		v.warn("High confidence needs at least two verified evidence entries; it is shown as Medium.")
		return ConfidenceMedium
	}
	return c
}

// textReferences flags [log:N] references in free text to entries that were
// not retrieved.
func (v *validator) textReferences(r Report) {
	texts := []string{r.Title, r.ExecutiveSummary, r.TimePeriod.Description, r.RootCause.Summary, r.RootCause.Reasoning,
		r.Impact.Operational, r.Impact.Business}
	for _, s := range r.AffectedServices {
		texts = append(texts, s.Impact)
	}
	for _, e := range r.LogEvidence {
		texts = append(texts, e.Description)
	}
	for _, p := range r.ErrorPatterns {
		texts = append(texts, p.Pattern, p.Description)
	}
	for _, s := range r.Remediation {
		texts = append(texts, s.Step)
	}
	flagged := map[int64]bool{}
	for _, t := range texts {
		for _, m := range logRefRe.FindAllStringSubmatch(t, -1) {
			id, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil {
				continue
			}
			if _, ok := v.g.Evidence[id]; !ok && !flagged[id] {
				flagged[id] = true
			}
		}
	}
	ids := make([]int64, 0, len(flagged))
	for id := range flagged {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		v.warn("The text mentions log %d, which was not retrieved during this investigation; it is shown as unknown.", id)
	}
}

// cleanText trims, drops control characters other than newlines and tabs,
// and clips to n characters.
func cleanText(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	return clipRunes(s, n)
}

// oneLine is cleanText with all whitespace runs collapsed to one space.
func oneLine(s string, n int) string {
	return clipRunes(strings.Join(strings.Fields(cleanText(s, n*2)), " "), n)
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func containsInt(list []int64, id int64) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}
