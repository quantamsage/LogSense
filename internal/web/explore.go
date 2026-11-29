package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"logsense/internal/logstore"
)

const surroundingEvents = 5

// filterForm is the explorer's filter as submitted, kept verbatim so the form
// can be redisplayed exactly as typed when validation fails.
type filterForm struct {
	Query     string
	Levels    map[string]bool
	Service   string
	Component string
	Upload    string
	Start     string
	End       string
	Order     string // "desc" (default) or "asc"
}

// parseFilter reads explorer query parameters. All validation happens in
// logstore.Filter.Normalize, the same code the dashboard and AI tools use.
func parseFilter(q url.Values) (filterForm, logstore.Filter, []string) {
	form := filterForm{
		Query: q.Get("q"), Service: q.Get("service"), Component: q.Get("component"),
		Upload: q.Get("upload"), Start: q.Get("start"), End: q.Get("end"),
		Levels: map[string]bool{}, Order: "desc",
	}
	if q.Get("order") == "asc" {
		form.Order = "asc"
	}
	var problems []string
	f := logstore.Filter{Query: form.Query, Service: form.Service, Component: form.Component}
	for _, l := range q["level"] {
		form.Levels[strings.ToUpper(l)] = true
		f.Levels = append(f.Levels, l)
	}
	if form.Upload != "" {
		id, err := strconv.ParseInt(form.Upload, 10, 64)
		if err != nil || id <= 0 {
			problems = append(problems, "upload must be chosen from the list")
		}
		f.UploadID = id
	}
	var err error
	if f.Start, err = logstore.ParseTimeInput(form.Start); err != nil {
		problems = append(problems, "from: "+userMessage(err))
	}
	if f.End, err = logstore.ParseTimeInput(form.End); err != nil {
		problems = append(problems, "to: "+userMessage(err))
	}
	if len(problems) > 0 {
		return form, logstore.Filter{}, problems
	}
	f, err = f.Normalize()
	if err != nil {
		return form, logstore.Filter{}, []string{userMessage(err)}
	}
	return form, f, nil
}

// userMessage strips the sentinel prefix from validation errors.
func userMessage(err error) string {
	return strings.TrimPrefix(err.Error(), logstore.ErrInvalidFilter.Error()+": ")
}

// filterQuery encodes a filter back into explorer query parameters.
func filterQuery(form filterForm) url.Values {
	v := url.Values{}
	set := func(k, val string) {
		if strings.TrimSpace(val) != "" {
			v.Set(k, val)
		}
	}
	set("q", form.Query)
	for _, l := range logstore.Levels {
		if form.Levels[l] {
			v.Add("level", l)
		}
	}
	set("service", form.Service)
	set("component", form.Component)
	set("upload", form.Upload)
	set("start", form.Start)
	set("end", form.End)
	if form.Order == "asc" {
		v.Set("order", "asc")
	}
	return v
}

type explorerData struct {
	Form       filterForm
	Levels     []string
	Services   []string
	Components []string
	Uploads    []logstore.Upload
	Errors     []string
	Entries    []logstore.LogRow
	Total      int64
	Filtered   bool
	NextURL    string // older entries when newest first
	PrevURL    string
	FirstURL   string
	ResetURL   string
}

func (s *Server) handleExplorer(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := userFrom(ctx).ID
	q := r.URL.Query()
	form, f, problems := parseFilter(q)

	data := explorerData{Form: form, Levels: logstore.Levels, Errors: problems, ResetURL: "/logs"}
	var err error
	if data.Services, err = s.logs.Services(ctx, userID); err == nil {
		if data.Components, err = s.logs.Components(ctx, userID); err == nil {
			data.Uploads, err = s.logs.ListUploads(ctx, userID, 200)
		}
	}
	if err != nil {
		s.logger.Error("explorer facets", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	if len(problems) > 0 {
		s.render(w, r, http.StatusBadRequest, "logs.html", "Log explorer", data)
		return
	}

	req := logstore.PageRequest{Limit: logstore.DefaultPageSize, Asc: form.Order == "asc"}
	for _, p := range []struct {
		name string
		dst  **logstore.Cursor
	}{{"after", &req.After}, {"before", &req.Before}} {
		if raw := q.Get(p.name); raw != "" {
			c, err := logstore.ParseCursor(raw)
			if err != nil {
				data.Errors = []string{userMessage(err)}
				s.render(w, r, http.StatusBadRequest, "logs.html", "Log explorer", data)
				return
			}
			*p.dst = &c
		}
	}
	if req.After != nil && req.Before != nil {
		req.Before = nil
	}

	page, err := s.logs.SearchLogs(ctx, userID, f, req)
	if err == nil {
		data.Total, err = s.logs.CountLogs(ctx, userID, f)
	}
	if err != nil {
		s.logger.Error("explorer search", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	data.Entries = page.Entries
	base := filterQuery(form)
	data.Filtered = len(base) > 0 && !(len(base) == 1 && base.Has("order"))
	link := func(param string, c logstore.Cursor) string {
		v := filterQuery(form)
		v.Set(param, c.String())
		return "/logs?" + v.Encode()
	}
	if len(page.Entries) > 0 {
		if page.HasMore {
			data.NextURL = link("after", page.Last())
		}
		if page.HasPrev {
			data.PrevURL = link("before", page.First())
			data.FirstURL = "/logs"
			if enc := base.Encode(); enc != "" {
				data.FirstURL += "?" + enc
			}
		}
	}
	s.render(w, r, http.StatusOK, "logs.html", "Log explorer", data)
}

type logDetailData struct {
	Entry       logstore.LogEntry
	Before      []logstore.LogRow
	After       []logstore.LogRow
	SameService bool
}

func (s *Server) handleLogDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	ctx := r.Context()
	userID := userFrom(ctx).ID
	entry, err := s.logs.GetLog(ctx, userID, id)
	if errors.Is(err, logstore.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound)
		return
	}
	if err != nil {
		s.logger.Error("get log", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	sameService := r.URL.Query().Get("context") == "service" && entry.Service != ""
	before, after, err := s.logs.Surrounding(ctx, userID, entry, sameService, surroundingEvents)
	if err != nil {
		s.logger.Error("surrounding logs", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, "log_detail.html", "Log entry #"+strconv.FormatInt(id, 10), logDetailData{
		Entry: entry, Before: before, After: after, SameService: sameService,
	})
}
