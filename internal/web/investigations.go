package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"logsense/internal/investigation"
)

const (
	recentInvestigations  = 5
	historyInvestigations = 200
	// refreshSeconds is how often a running investigation's page reloads
	// (meta refresh: no script needed, so the strict CSP holds).
	refreshSeconds   = 3
	maxShownJSON     = 6000
	maxShownArgsJSON = 2000
)

var exampleQuestions = []string{
	"Why is my application returning so many HTTP 500 errors?",
	"Which service is experiencing the most errors?",
	"What happened immediately before the database errors?",
	"Have errors increased compared to the previous period?",
	"What is the most likely cause of the payment failures?",
}

type investigatePageData struct {
	Enabled   bool
	Model     string
	Question  string
	Error     string
	Examples  []string
	Recent    []investigation.Investigation
	MaxLength int
}

func (s *Server) aiEnabled() bool { return s.investigations != nil && s.investigations.Enabled() }

func (s *Server) handleInvestigatePage(w http.ResponseWriter, r *http.Request) {
	s.renderInvestigate(w, r, http.StatusOK, "", "")
}

func (s *Server) renderInvestigate(w http.ResponseWriter, r *http.Request, status int, question, problem string) {
	data := investigatePageData{Enabled: s.aiEnabled(), Question: question, Error: problem,
		Examples: exampleQuestions, MaxLength: investigation.MaxQuestionLength}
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

func (s *Server) handleStartInvestigation(w http.ResponseWriter, r *http.Request) {
	question := r.PostFormValue("question")
	if !s.aiEnabled() {
		s.renderInvestigate(w, r, http.StatusServiceUnavailable, question, "AI investigations are not configured on this server.")
		return
	}
	id, err := s.investigations.Start(r.Context(), userFrom(r.Context()).ID, question)
	switch {
	case err == nil:
		http.Redirect(w, r, "/investigations/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
	case errors.Is(err, investigation.ErrInvalidQuestion):
		s.renderInvestigate(w, r, http.StatusBadRequest, question,
			strings.TrimPrefix(err.Error(), investigation.ErrInvalidQuestion.Error()+": "))
	case errors.Is(err, investigation.ErrBusy):
		s.renderInvestigate(w, r, http.StatusConflict, question, err.Error())
	case errors.Is(err, investigation.ErrTooManyRunning), errors.Is(err, investigation.ErrShuttingDown),
		errors.Is(err, investigation.ErrNotConfigured):
		s.renderInvestigate(w, r, http.StatusServiceUnavailable, question, err.Error())
	default:
		s.logger.Error("start investigation", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
	}
}

func (s *Server) handleInvestigationList(w http.ResponseWriter, r *http.Request) {
	var list []investigation.Investigation
	if s.investigations != nil {
		var err error
		list, err = s.investigations.List(r.Context(), userFrom(r.Context()).ID, investigation.ListOptions{Limit: historyInvestigations})
		if err != nil {
			s.logger.Error("list investigations", "err", err)
			s.renderError(w, r, http.StatusInternalServerError)
			return
		}
	}
	s.render(w, r, http.StatusOK, "investigations.html", "Investigation history",
		map[string]any{"Investigations": list, "Enabled": s.aiEnabled()})
}

// ------------------------------------------------------------------ detail

type segment struct {
	Text   string
	LogID  int64
	Status string // citation status for log references
}

type renderedSection struct {
	Title    string
	Key      string
	Segments []segment
}

type renderedCall struct {
	investigation.ToolCall
	ArgumentsPretty string
	ResultPretty    string
	ResultClipped   bool
}

type investigationDetail struct {
	Inv            investigation.Investigation
	Running        bool
	RefreshSeconds int
	Sections       []renderedSection
	Calls          []renderedCall
	Flagged        []investigation.Citation
	Verified       []investigation.Citation
	TimeoutSeconds int
}

func (s *Server) handleInvestigationDetail(w http.ResponseWriter, r *http.Request) {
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
	if err != nil {
		s.logger.Error("get investigation", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	calls, err := s.investigations.ToolCalls(ctx, userID, id)
	if err != nil {
		s.logger.Error("investigation tool calls", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	data := investigationDetail{Inv: inv, Running: inv.Status == investigation.StatusRunning, RefreshSeconds: refreshSeconds,
		TimeoutSeconds: int(s.investigations.Timeout().Seconds())}
	statuses := map[int64]investigation.CitationStatus{}
	for _, c := range inv.Meta.Citations {
		statuses[c.LogID] = c.Status
		if c.Status == investigation.CitationVerified {
			data.Verified = append(data.Verified, c)
		} else {
			data.Flagged = append(data.Flagged, c)
		}
	}
	for _, sec := range investigation.ParseSections(inv.Result) {
		data.Sections = append(data.Sections, renderedSection{Title: sec.Title, Key: sec.Key, Segments: linkCitations(sec.Body, statuses)})
	}
	for _, c := range calls {
		rc := renderedCall{ToolCall: c}
		rc.ArgumentsPretty, _ = prettyJSON(c.Arguments, maxShownArgsJSON)
		rc.ResultPretty, rc.ResultClipped = prettyJSON(c.Result, maxShownJSON)
		data.Calls = append(data.Calls, rc)
	}
	s.render(w, r, http.StatusOK, "investigation_detail.html", "Investigation #"+strconv.FormatInt(id, 10), data)
}

var citeRe = regexp.MustCompile(`\[log:\s*(\d{1,18})\]`)

// linkCitations splits text into plain segments and [log:N] references. The
// template escapes the text and links only references to the user's own
// entries; unknown IDs are shown as flagged, without a link.
func linkCitations(text string, statuses map[int64]investigation.CitationStatus) []segment {
	var out []segment
	last := 0
	for _, m := range citeRe.FindAllStringSubmatchIndex(text, -1) {
		if m[0] > last {
			out = append(out, segment{Text: text[last:m[0]]})
		}
		id, err := strconv.ParseInt(text[m[2]:m[3]], 10, 64)
		if err != nil || id <= 0 {
			out = append(out, segment{Text: text[m[0]:m[1]]})
		} else {
			st, ok := statuses[id]
			if !ok {
				st = investigation.CitationUnknown // beyond the verification cap: never trusted
			}
			out = append(out, segment{LogID: id, Status: string(st)})
		}
		last = m[1]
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
