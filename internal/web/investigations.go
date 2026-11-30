package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"logsense/internal/incident"
	"logsense/internal/investigation"
)

const (
	recentInvestigations  = 5
	investigationsPerPage = 25
	// refreshSeconds is how often a running investigation's page reloads when
	// JavaScript is off (meta refresh inside <noscript>); with JavaScript the
	// external poller updates the progress list from the status endpoint.
	refreshSeconds   = 3
	maxShownJSON     = 6000
	maxShownArgsJSON = 2000
)

// starterQuestions are offered as one-click starting points.
var starterQuestions = []string{
	"Why is my application returning so many HTTP 500 errors?",
	"Which service is experiencing the most errors, and why?",
	"What happened immediately before the first database error?",
	"Have errors increased compared to the previous hour?",
	"Are there authentication failures, and what is causing them?",
	"Are failures in different services related to each other?",
}

// followUpSuggestions are offered under a finished turn.
var followUpSuggestions = []string{
	"What happened just before the first of these errors?",
	"Which other services were affected at the same time?",
	"Has the error rate changed compared to the previous hour?",
	"What should I check first to confirm the root cause?",
}

type investigatePageData struct {
	Enabled   bool
	Model     string
	Question  string
	Error     string
	Starters  []string
	Recent    []investigation.Investigation
	MaxLength int
}

func (s *Server) aiEnabled() bool { return s.investigations != nil && s.investigations.Enabled() }

func (s *Server) handleInvestigatePage(w http.ResponseWriter, r *http.Request) {
	s.renderInvestigate(w, r, http.StatusOK, "", "")
}

func (s *Server) renderInvestigate(w http.ResponseWriter, r *http.Request, status int, question, problem string) {
	data := investigatePageData{Enabled: s.aiEnabled(), Question: question, Error: problem,
		Starters: starterQuestions, MaxLength: investigation.MaxQuestionLength}
	if s.investigations != nil {
		data.Model = s.investigations.ModelName()
		recent, err := s.investigations.List(r.Context(), userFrom(r.Context()).ID, investigation.ListOptions{Limit: recentInvestigations})
		if err != nil {
			s.logger.Error("list investigations", "err", err)
			s.renderError(w, r, http.StatusInternalServerError)
			return
		}
		data.Recent = recent
	}
	s.render(w, r, status, "investigate.html", "AI investigation", data)
}

// questionFrom reads the typed question, or the starter chip that was
// clicked when the text box is empty.
func questionFrom(r *http.Request) string {
	q := r.PostFormValue("question")
	if strings.TrimSpace(q) == "" {
		q = r.PostFormValue("starter")
	}
	return q
}

func (s *Server) handleStartInvestigation(w http.ResponseWriter, r *http.Request) {
	question := questionFrom(r)
	if !s.aiEnabled() {
		s.renderInvestigate(w, r, http.StatusServiceUnavailable, question, "AI investigations are not configured on this server.")
		return
	}
	id, err := s.investigations.Start(r.Context(), userFrom(r.Context()).ID, question)
	if err == nil {
		http.Redirect(w, r, "/investigations/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	status, msg := startErrorStatus(err)
	if status == http.StatusInternalServerError {
		s.logger.Error("start investigation", "err", err)
		s.renderError(w, r, status)
		return
	}
	s.renderInvestigate(w, r, status, question, msg)
}

// startErrorStatus maps a start or follow-up error to an HTTP status and a
// message safe to show.
func startErrorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, investigation.ErrInvalidQuestion):
		return http.StatusBadRequest, strings.TrimPrefix(err.Error(), investigation.ErrInvalidQuestion.Error()+": ")
	case errors.Is(err, investigation.ErrBusy), errors.Is(err, investigation.ErrStillRunning), errors.Is(err, investigation.ErrTooManyTurns):
		return http.StatusConflict, err.Error()
	case errors.Is(err, investigation.ErrTooManyRunning), errors.Is(err, investigation.ErrShuttingDown),
		errors.Is(err, investigation.ErrNotConfigured):
		return http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, investigation.ErrNotFound):
		return http.StatusNotFound, ""
	}
	return http.StatusInternalServerError, ""
}

type historyPageData struct {
	Investigations []investigation.Investigation
	Enabled        bool
	Query          string
	Status         string
	Statuses       []investigation.Status
	Filtered       bool
	Pager
}

func (s *Server) handleInvestigationList(w http.ResponseWriter, r *http.Request) {
	data := historyPageData{Enabled: s.aiEnabled(), Query: strings.TrimSpace(r.URL.Query().Get("q")),
		Statuses: []investigation.Status{investigation.StatusRunning, investigation.StatusCompleted, investigation.StatusIncomplete, investigation.StatusFailed}}
	if len([]rune(data.Query)) > 200 {
		data.Query = string([]rune(data.Query)[:200])
	}
	status := investigation.ParseStatus(r.URL.Query().Get("status"))
	data.Status = string(status)
	data.Filtered = data.Query != "" || status != ""
	page := pageParam(r)
	data.Pager = Pager{Page: page}
	if s.investigations != nil {
		list, err := s.investigations.List(r.Context(), userFrom(r.Context()).ID,
			investigation.ListOptions{Query: data.Query, Status: status, Limit: investigationsPerPage + 1, Offset: (page - 1) * investigationsPerPage})
		if err != nil {
			s.logger.Error("list investigations", "err", err)
			s.renderError(w, r, http.StatusInternalServerError)
			return
		}
		more := len(list) > investigationsPerPage
		if more {
			list = list[:investigationsPerPage]
		}
		data.Investigations, data.Pager = list, newPager(r, page, more)
	}
	s.render(w, r, http.StatusOK, "investigations.html", "Investigation history", data)
}

// ------------------------------------------------------------------ detail

type segment struct {
	Text   string
	LogID  int64
	Status string // citation status for log references
	// Level and LevelName are set for evidence-level labels such as
	// [Confirmed].
	Level     string
	LevelName string
}

type renderedSection struct {
	Title    string
	Key      string
	Segments []segment
}

type renderedCall struct {
	investigation.ToolCall
	Label           string
	ArgumentsPretty string
	ResultPretty    string
	ResultClipped   bool
}

// evidenceRow is one retrieved log entry in the evidence panel.
type evidenceRow struct {
	investigation.EvidenceEntry
	Cited bool
	// Deleted: the entry no longer exists (its upload was deleted).
	Deleted bool
}

// evidenceGroup is the entries one tool call returned.
type evidenceGroup struct {
	Seq       int
	Label     string
	Rows      []evidenceRow
	CitedRows int
}

// turnView is one question of the thread with everything shown for it.
type turnView struct {
	investigation.Turn
	Running  bool
	Steps    []step
	Sections []renderedSection
	Calls    []renderedCall
	Verified []investigation.Citation
	Flagged  []investigation.Citation
	// Evidence groups the retrieved entries by tool call; EvidenceCount is
	// the number of distinct entries and CitedCount how many were cited.
	Evidence      []evidenceGroup
	EvidenceCount int
	CitedCount    int
}

type investigationDetail struct {
	Inv            investigation.Investigation
	Running        bool
	RefreshSeconds int
	TimeoutSeconds int
	Turns          []turnView
	// Follow-up form state.
	Enabled       bool
	CanFollowUp   bool
	AtTurnLimit   bool
	MaxTurns      int
	MaxLength     int
	Suggestions   []string
	FollowUpDraft string
	FollowUpError string
	// Incident reports of this investigation.
	Reports          []incident.Stored
	ReportsEnabled   bool
	CanReport        bool
	HasCompletedTurn bool
	ReportsRemaining int
	ReportError      string
	ReportTimeout    int
	MaxReports       int
}

// detailState carries form state (a rejected follow-up, a failed report)
// back to the investigation page.
type detailState struct {
	Draft         string
	FollowUpError string
	ReportError   string
}

func (s *Server) handleInvestigationDetail(w http.ResponseWriter, r *http.Request) {
	s.renderDetail(w, r, http.StatusOK, detailState{})
}

func (s *Server) renderDetail(w http.ResponseWriter, r *http.Request, status int, state detailState) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.investigations == nil {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	ctx := r.Context()
	userID := userFrom(ctx).ID
	inv, err := s.investigations.Get(ctx, userID, id)
	if errors.Is(err, investigation.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	var turns []investigation.Turn
	var calls []investigation.ToolCall
	if err == nil {
		turns, err = s.investigations.Turns(ctx, userID, id)
	}
	if err == nil {
		calls, err = s.investigations.ToolCalls(ctx, userID, id)
	}
	if err != nil {
		s.logger.Error("investigation detail", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	running := inv.Status == investigation.StatusRunning
	data := investigationDetail{Inv: inv, Running: running, RefreshSeconds: refreshSeconds,
		TimeoutSeconds: int(s.investigations.Timeout().Seconds()),
		Enabled:        s.aiEnabled(), MaxTurns: investigation.MaxTurns, MaxLength: investigation.MaxQuestionLength,
		AtTurnLimit: len(turns) >= investigation.MaxTurns, Suggestions: followUpSuggestions,
		FollowUpDraft: state.Draft, FollowUpError: state.FollowUpError, ReportError: state.ReportError}
	data.CanFollowUp = data.Enabled && !running && !data.AtTurnLimit
	if s.reports != nil {
		data.Reports, err = s.reports.Store().ForInvestigation(ctx, userID, id)
		if err != nil {
			s.logger.Error("investigation reports", "err", err)
			s.renderError(w, r, http.StatusInternalServerError)
			return
		}
		data.ReportTimeout = int(s.reports.Timeout().Seconds())
	}
	data.ReportsEnabled = s.reportsEnabled()
	data.MaxReports = incident.MaxReportsPerInvestigation
	data.ReportsRemaining = incident.MaxReportsPerInvestigation - len(data.Reports)
	// Citations of entries whose upload was deleted are shown as unknown.
	exists, err := s.existingCitations(r, userID, turns, calls)
	if err != nil {
		s.logger.Error("investigation citations", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	byTurn := callsByTurn(turns, calls)
	for _, t := range turns {
		if t.Status == investigation.StatusCompleted && strings.TrimSpace(t.Result) != "" {
			data.HasCompletedTurn = true
		}
		data.Turns = append(data.Turns, buildTurnView(t, byTurn[t.ID], exists))
	}
	data.CanReport = data.ReportsEnabled && !running && data.HasCompletedTurn && data.ReportsRemaining > 0
	s.render(w, r, status, "investigation_detail.html", "Investigation #"+strconv.FormatInt(id, 10), data)
}

// existingCitations returns which log IDs cited or retrieved in the
// investigation still exist for the user.
func (s *Server) existingCitations(r *http.Request, userID int64, turns []investigation.Turn, calls []investigation.ToolCall) (map[int64]bool, error) {
	var ids []int64
	for _, t := range turns {
		for _, c := range t.Meta.Citations {
			ids = append(ids, c.LogID)
		}
	}
	for _, c := range calls {
		for _, e := range investigation.ExtractEvidence(c) {
			ids = append(ids, e.ID)
		}
	}
	entries, err := s.logs.EntriesByID(r.Context(), userID, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(entries))
	for id := range entries {
		out[id] = true
	}
	return out, nil
}

// buildTurnView prepares one turn for display. exists says which log IDs
// still exist; a citation of a deleted entry is shown as unknown, whatever
// its status was when the answer was checked. A nil exists skips the check.
func buildTurnView(t investigation.Turn, calls []investigation.ToolCall, exists map[int64]bool) turnView {
	v := turnView{Turn: t, Running: t.Status == investigation.StatusRunning}
	statuses := map[int64]investigation.CitationStatus{}
	for _, c := range t.Meta.Citations {
		if exists != nil && !exists[c.LogID] {
			c.Status = investigation.CitationUnknown
		}
		statuses[c.LogID] = c.Status
		if c.Status == investigation.CitationVerified {
			v.Verified = append(v.Verified, c)
		} else {
			v.Flagged = append(v.Flagged, c)
		}
	}
	for _, sec := range investigation.ParseSections(t.Result) {
		v.Sections = append(v.Sections, renderedSection{Title: sec.Title, Key: sec.Key, Segments: linkCitations(sec.Body, statuses)})
	}
	seen := map[int64]bool{}
	cited := map[int64]bool{}
	for _, c := range calls {
		st := stepOf(c)
		if rows := investigation.ExtractEvidence(c); len(rows) > 0 {
			g := evidenceGroup{Seq: c.Seq, Label: st.Label}
			for _, e := range rows {
				_, isCited := statuses[e.ID]
				g.Rows = append(g.Rows, evidenceRow{EvidenceEntry: e, Cited: isCited, Deleted: exists != nil && !exists[e.ID]})
				if isCited {
					g.CitedRows++
					cited[e.ID] = true
				}
				seen[e.ID] = true
			}
			v.Evidence = append(v.Evidence, g)
		}
		v.Steps = append(v.Steps, st)
		rc := renderedCall{ToolCall: c, Label: st.Label}
		rc.ArgumentsPretty, _ = prettyJSON(c.Arguments, maxShownArgsJSON)
		rc.ResultPretty, rc.ResultClipped = prettyJSON(c.Result, maxShownJSON)
		v.Calls = append(v.Calls, rc)
	}
	v.EvidenceCount, v.CitedCount = len(seen), len(cited)
	return v
}

func (s *Server) handleFollowUp(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.investigations == nil {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	question := questionFrom(r)
	if !s.aiEnabled() {
		s.renderDetail(w, r, http.StatusServiceUnavailable, detailState{Draft: question, FollowUpError: "AI investigations are not configured on this server."})
		return
	}
	n, err := s.investigations.FollowUp(r.Context(), userFrom(r.Context()).ID, id, question)
	if err == nil {
		http.Redirect(w, r, "/investigations/"+strconv.FormatInt(id, 10)+"#turn-"+strconv.Itoa(n), http.StatusSeeOther)
		return
	}
	status, msg := startErrorStatus(err)
	switch status {
	case http.StatusNotFound:
		s.renderError(w, r, status)
	case http.StatusInternalServerError:
		s.logger.Error("follow-up", "err", err)
		s.renderError(w, r, status)
	default:
		s.renderDetail(w, r, status, detailState{Draft: question, FollowUpError: msg})
	}
}

var citeRe = regexp.MustCompile(`\[log:\s*(\d{1,18})\]`)

// linkCitations splits text into plain segments, [log:N] references and
// evidence-level labels. The template escapes the text and links only
// references to the user's own entries; unknown IDs are shown as flagged,
// without a link.
func linkCitations(text string, statuses map[int64]investigation.CitationStatus) []segment {
	type match struct {
		start, end int
		seg        segment
	}
	var ms []match
	for _, m := range citeRe.FindAllStringSubmatchIndex(text, -1) {
		id, err := strconv.ParseInt(text[m[2]:m[3]], 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		st, ok := statuses[id]
		if !ok {
			st = investigation.CitationUnknown // beyond the verification cap: never trusted
		}
		ms = append(ms, match{m[0], m[1], segment{LogID: id, Status: string(st)}})
	}
	for _, m := range investigation.EvidenceLevelRe.FindAllStringSubmatchIndex(text, -1) {
		key, name := investigation.EvidenceLevel(text[m[2]:m[3]])
		ms = append(ms, match{m[0], m[1], segment{Level: key, LevelName: name}})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].start < ms[j].start })
	var out []segment
	last := 0
	for _, m := range ms {
		if m.start < last {
			continue // overlapping match
		}
		if m.start > last {
			out = append(out, segment{Text: text[last:m.start]})
		}
		out = append(out, m.seg)
		last = m.end
	}
	if last < len(text) {
		out = append(out, segment{Text: text[last:]})
	}
	return out
}

// prettyJSON indents stored JSON for display, clipped to max bytes.
func prettyJSON(s string, max int) (string, bool) {
	if s == "" {
		return "", false
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, []byte(s), "", "  "); err != nil {
		buf.Reset()
		buf.WriteString(s)
	}
	out := buf.String()
	if len(out) > max {
		cut := max
		for cut > 0 && (out[cut]&0xC0) == 0x80 {
			cut--
		}
		return out[:cut] + "\n…", true
	}
	return out, false
}
