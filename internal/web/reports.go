package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"logsense/internal/incident"
	"logsense/internal/investigation"
	"logsense/internal/logstore"
)

const reportsPerPage = 25

func (s *Server) reportsEnabled() bool { return s.reports != nil && s.reports.Enabled() }

// reportSummary is one row of the reports list.
type reportsPageData struct {
	Reports []incident.Stored
	Enabled bool
	pager
}

// pager is the state of a paginated list; PrevURL and NextURL are empty at
// the ends.
type pager struct {
	Page    int
	PrevURL string
	NextURL string
}

// newPager builds links for page p of a list at base, keeping the other
// query parameters.
func newPager(r *http.Request, p int, hasNext bool) pager {
	link := func(n int) string {
		q := r.URL.Query()
		if n <= 1 {
			q.Del("page")
		} else {
			q.Set("page", strconv.Itoa(n))
		}
		if len(q) == 0 {
			return r.URL.Path
		}
		return r.URL.Path + "?" + q.Encode()
	}
	pg := pager{Page: p}
	if p > 1 {
		pg.PrevURL = link(p - 1)
	}
	if hasNext {
		pg.NextURL = link(p + 1)
	}
	return pg
}

func (s *Server) handleReportList(w http.ResponseWriter, r *http.Request) {
	page := pageParam(r)
	data := reportsPageData{Enabled: s.reportsEnabled(), pager: pager{Page: page}}
	if s.reports != nil {
		list, more, err := s.reports.Store().List(r.Context(), userFrom(r.Context()).ID, reportsPerPage, (page-1)*reportsPerPage)
		if err != nil {
			s.logger.Error("list reports", "err", err)
			s.renderError(w, r, http.StatusInternalServerError)
			return
		}
		data.Reports, data.pager = list, newPager(r, page, more)
	}
	s.render(w, r, http.StatusOK, "reports.html", "Incident reports", data)
}

// pageParam reads a 1-based ?page= value (bounded, default 1).
func pageParam(r *http.Request) int {
	p, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || p < 1 {
		return 1
	}
	return min(p, 10000)
}

// handleGenerateReport writes a report synchronously: a report is one model
// call without tools, so it usually takes seconds to a minute. The write
// deadline is extended to the AI time limit for this request only.
func (s *Server) handleGenerateReport(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.investigations == nil {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	userID := userFrom(r.Context()).ID
	if _, err := s.investigations.Get(r.Context(), userID, id); errors.Is(err, investigation.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound)
		return
	} else if err != nil {
		s.logger.Error("get investigation", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	if !s.reportsEnabled() {
		s.renderDetail(w, r, http.StatusServiceUnavailable, detailState{ReportError: incident.ErrNotConfigured.Error()})
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(s.reports.Timeout() + 30*time.Second))

	reportID, err := s.reports.Generate(r.Context(), userID, id)
	if err == nil {
		http.Redirect(w, r, "/reports/"+strconv.FormatInt(reportID, 10), http.StatusSeeOther)
		return
	}
	var gerr *incident.GenerationError
	switch {
	case errors.Is(err, incident.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound)
	case errors.Is(err, incident.ErrBusy), errors.Is(err, incident.ErrReportLimit), errors.Is(err, incident.ErrNotReady):
		s.renderDetail(w, r, http.StatusConflict, detailState{ReportError: err.Error()})
	case errors.Is(err, incident.ErrNotConfigured):
		s.renderDetail(w, r, http.StatusServiceUnavailable, detailState{ReportError: err.Error()})
	case errors.As(err, &gerr):
		s.renderDetail(w, r, http.StatusBadGateway, detailState{ReportError: gerr.Message})
	default:
		s.logger.Error("generate report", "investigation", id, "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
	}
}

// loadReport reads the {id} report of the signed-in user, writing a 404 (or
// 500) itself when it cannot.
func (s *Server) loadReport(w http.ResponseWriter, r *http.Request) (incident.Stored, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.reports == nil {
		s.renderError(w, r, http.StatusNotFound)
		return incident.Stored{}, false
	}
	st, err := s.reports.Store().Get(r.Context(), userFrom(r.Context()).ID, id)
	if errors.Is(err, incident.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound)
		return incident.Stored{}, false
	}
	if err != nil {
		s.logger.Error("get report", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return incident.Stored{}, false
	}
	return st, true
}

// reportEvidence is one evidence row with the entry's current state.
type reportEvidence struct {
	incident.LogEvidence
	Exists bool
	Entry  logstore.LogRow
}

type reportView struct {
	R        incident.Stored
	Summary  []segment
	Root     []segment
	Reason   []segment
	Period   []segment
	Ops      []segment
	Business []segment
	Evidence []reportEvidence
	RootIDs  []reportEvidence
	Deleted  int
	// PeriodURL opens the period's errors in the explorer.
	PeriodURL string
	// Regeneration state.
	CanRegenerate bool
	Remaining     int
	Enabled       bool
}

func (s *Server) handleReportDetail(w http.ResponseWriter, r *http.Request) {
	st, ok := s.loadReport(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	userID := userFrom(ctx).ID
	rep := st.Report
	grounded := []int64{}
	for _, e := range rep.LogEvidence {
		grounded = append(grounded, e.LogID)
	}
	grounded = append(grounded, rep.RootCause.EvidenceLogIDs...)
	entries, err := s.logs.EntriesByID(ctx, userID, grounded)
	if err != nil {
		s.logger.Error("report evidence", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	// Only entries that were validated as evidence and still exist are
	// linked; any other [log:N] in the text is shown as unknown.
	statuses := map[int64]investigation.CitationStatus{}
	for id := range entries {
		statuses[id] = investigation.CitationVerified
	}
	v := reportView{R: st, Enabled: s.reportsEnabled()}
	v.Summary = linkCitations(rep.ExecutiveSummary, statuses)
	v.Root = linkCitations(rep.RootCause.Summary, statuses)
	v.Reason = linkCitations(rep.RootCause.Reasoning, statuses)
	v.Period = linkCitations(rep.TimePeriod.Description, statuses)
	v.Ops = linkCitations(rep.Impact.Operational, statuses)
	v.Business = linkCitations(rep.Impact.Business, statuses)
	if start, end := rep.TimePeriod.StartTime(), rep.TimePeriod.EndTime(); !start.IsZero() && !end.IsZero() {
		q := url.Values{"start": {logstore.FormatTimeInput(start)}, "end": {logstore.FormatTimeInput(end.Add(time.Second))},
			"level": {"ERROR", "FATAL"}}
		v.PeriodURL = "/logs?" + q.Encode()
	}
	for _, e := range rep.LogEvidence {
		entry, exists := entries[e.LogID]
		v.Evidence = append(v.Evidence, reportEvidence{LogEvidence: e, Exists: exists, Entry: entry})
		if !exists {
			v.Deleted++
		}
	}
	for _, id := range rep.RootCause.EvidenceLogIDs {
		entry, exists := entries[id]
		v.RootIDs = append(v.RootIDs, reportEvidence{LogEvidence: incident.LogEvidence{LogID: id}, Exists: exists, Entry: entry})
	}
	siblings, err := s.reports.Store().ForInvestigation(ctx, userID, st.InvestigationID)
	if err != nil {
		s.logger.Error("report siblings", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	v.Remaining = incident.MaxReportsPerInvestigation - len(siblings)
	v.CanRegenerate = v.Enabled && v.Remaining > 0
	s.render(w, r, http.StatusOK, "report_detail.html", st.Title, v)
}

func (s *Server) handleReportMarkdown(w http.ResponseWriter, r *http.Request) {
	st, ok := s.loadReport(w, r)
	if !ok {
		return
	}
	writeDownload(w, "text/markdown; charset=utf-8", incident.Filename(st, "md"), []byte(incident.Markdown(st)))
}

// reportJSON is the downloadable JSON form of a report.
type reportJSON struct {
	ID              int64           `json:"id"`
	InvestigationID int64           `json:"investigation_id"`
	Question        string          `json:"investigation_question"`
	Model           string          `json:"model"`
	CreatedAt       string          `json:"created_at"`
	Report          incident.Report `json:"report"`
	Warnings        []string        `json:"validation_warnings"`
}

func (s *Server) handleReportJSON(w http.ResponseWriter, r *http.Request) {
	st, ok := s.loadReport(w, r)
	if !ok {
		return
	}
	warnings := st.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	b, err := json.MarshalIndent(reportJSON{ID: st.ID, InvestigationID: st.InvestigationID, Question: st.Question, Model: st.Model,
		CreatedAt: st.CreatedAt.UTC().Format(time.RFC3339), Report: st.Report, Warnings: warnings}, "", "  ")
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	writeDownload(w, "application/json; charset=utf-8", incident.Filename(st, "json"), append(b, '\n'))
}

// writeDownload sends body as an attachment. The filename is already
// restricted to [a-z0-9.-] by incident.Filename, so it needs no quoting
// beyond the surrounding quotes.
func writeDownload(w http.ResponseWriter, contentType, filename string, body []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body) //nolint:errcheck
}
