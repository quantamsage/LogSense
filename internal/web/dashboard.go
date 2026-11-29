package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"logsense/internal/logstore"
)

const (
	topServices   = 8
	topMessages   = 10
	recentErrors  = 10
	rangeAll      = "all"
	rangeCustom   = "custom"
	timeCaptionTZ = "UTC"
)

// Preset ranges are anchored to the newest stored entry rather than the
// current time: uploaded logs are usually historical, so "the last hour"
// relative to now would often be empty. The page states the absolute range.
var rangePresets = []struct {
	Value string
	Label string
	Dur   time.Duration
}{
	{rangeAll, "All data", 0},
	{"1h", "Last hour of data", time.Hour},
	{"24h", "Last 24 hours of data", 24 * time.Hour},
	{"7d", "Last 7 days of data", 7 * 24 * time.Hour},
	{rangeCustom, "Custom range", 0},
}

// chartData is the only thing the browser receives for a chart: labels,
// non-negative counts and same-site explorer links, all built here. It is
// embedded as JSON (escaped by html/template) and drawn by static/js/charts.js.
type chartData struct {
	Label      string   `json:"label"`
	Unit       string   `json:"unit"`
	Labels     []string `json:"labels"`
	Values     []int64  `json:"values"`
	Links      []string `json:"links"`
	Horizontal bool     `json:"horizontal"`
}

type bucketRow struct {
	Label string
	Count int64
	Link  string
}

type serviceRow struct {
	logstore.ServiceErrors
	Link string
}

type dashboardData struct {
	Counts       logstore.Counts
	HasData      bool
	Range        string
	Presets      any
	StartInput   string
	EndInput     string
	Caption      string
	Anchor       time.Time
	Errors       []string
	Levels       logstore.LevelCounts
	TimeLimited  bool
	Interval     string
	ErrorChart   *chartData
	ErrorSummary string
	ErrorBuckets []bucketRow
	Services     []serviceRow
	ServiceChart *chartData
	Messages     []logstore.MessageGroup
	Recent       []logstore.LogRow
	ErrorsURL    string
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := userFrom(ctx).ID
	fail := func(what string, err error) {
		s.logger.Error("dashboard "+what, "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
	}

	data := dashboardData{Presets: rangePresets, Range: rangeAll}
	var err error
	if data.Counts, err = s.logs.UserCounts(ctx, userID); err != nil {
		fail("counts", err)
		return
	}
	first, last, dated, err := s.logs.DataSpan(ctx, userID)
	if err != nil {
		fail("span", err)
		return
	}

	// Resolve the selected range into a filter and a chart window [from, to).
	q := r.URL.Query()
	var f logstore.Filter
	var from, to time.Time
	status := http.StatusOK
	if dated {
		data.Anchor = last
		// Round the end up to a whole second so it fits datetime-local inputs
		// and links while still including the newest entry.
		end := last.Truncate(time.Second).Add(time.Second)
		from, to = first, end
		choice := q.Get("range")
		switch {
		case choice == "" || choice == rangeAll:
		case choice == rangeCustom:
			data.Range = rangeCustom
			data.StartInput, data.EndInput = q.Get("start"), q.Get("end")
			start, err1 := logstore.ParseTimeInput(data.StartInput)
			stop, err2 := logstore.ParseTimeInput(data.EndInput)
			switch {
			case err1 != nil:
				data.Errors = append(data.Errors, "from: "+userMessage(err1))
			case err2 != nil:
				data.Errors = append(data.Errors, "to: "+userMessage(err2))
			}
			if start.IsZero() {
				start = first.Truncate(time.Second)
			}
			if stop.IsZero() {
				stop = end
			}
			if len(data.Errors) == 0 && !start.Before(stop) {
				data.Errors = append(data.Errors, "the start of the range must be before its end")
			}
			from, to = start, stop
			f.Start, f.End = start, stop
		default:
			found := false
			for _, p := range rangePresets {
				if p.Value == choice && p.Dur > 0 {
					data.Range, found = p.Value, true
					from, to = end.Add(-p.Dur), end
					f.Start, f.End = from, to
				}
			}
			if !found {
				data.Errors = append(data.Errors, "unknown time range")
			}
		}
		if data.Range != rangeCustom {
			data.StartInput, data.EndInput = logstore.FormatTimeInput(from), logstore.FormatTimeInput(to)
		}
		if len(data.Errors) > 0 {
			status = http.StatusBadRequest
			f, from, to = logstore.Filter{}, first, end
			data.Range = rangeAll
		}
		data.Caption = fmt.Sprintf("%s – %s %s", from.UTC().Format("2 Jan 2006 15:04:05"),
			to.UTC().Format("2 Jan 2006 15:04:05"), timeCaptionTZ)
	}
	data.TimeLimited = f.HasTimeRange()

	if data.Levels, err = s.logs.CountByLevel(ctx, userID, f); err != nil {
		fail("levels", err)
		return
	}
	data.HasData = data.Counts.Records > 0 || data.Levels.Total > 0
	if !data.HasData {
		s.render(w, r, status, "dashboard.html", "Dashboard", data)
		return
	}

	// Explorer links share this range: "all" means no time restriction.
	linkRange := func(v url.Values, start, stop time.Time) {
		if data.TimeLimited || !start.IsZero() {
			v.Set("start", logstore.FormatTimeInput(start))
			v.Set("end", logstore.FormatTimeInput(stop))
		}
	}
	errorsLink := func(service string, hasService bool, start, stop time.Time) string {
		v := url.Values{}
		v["level"] = logstore.ErrorLevels
		if hasService {
			v.Set("service", service)
		}
		linkRange(v, start, stop)
		return "/logs?" + v.Encode()
	}
	var rangeStart, rangeEnd time.Time
	if data.TimeLimited {
		rangeStart, rangeEnd = f.Start, f.End
	}
	data.ErrorsURL = errorsLink("", false, rangeStart, rangeEnd)

	if dated {
		iv := logstore.ChooseInterval(to.Sub(from))
		data.Interval = string(iv)
		buckets, err := s.logs.ErrorSeries(ctx, userID, f, iv, from, to)
		if err != nil {
			fail("series", err)
			return
		}
		chart := &chartData{Label: "Errors (ERROR + FATAL) per " + string(iv), Unit: "errors"}
		var total int64
		peak := logstore.Bucket{}
		multiDay := from.UTC().YearDay() != to.Add(-time.Nanosecond).UTC().YearDay() || from.Year() != to.Year()
		for _, b := range buckets {
			label := bucketLabel(iv, b.Start, multiDay)
			// Links cover the part of the bucket inside the selected range.
			start, stop := b.Start, iv.Next(b.Start)
			if start.Before(from) {
				start = from
			}
			if stop.After(to) {
				stop = to
			}
			link := errorsLink("", false, start, stop)
			chart.Labels = append(chart.Labels, label)
			chart.Values = append(chart.Values, b.Count)
			chart.Links = append(chart.Links, link)
			total += b.Count
			if b.Count > peak.Count {
				peak = b
			}
			if b.Count > 0 {
				data.ErrorBuckets = append(data.ErrorBuckets, bucketRow{Label: label, Count: b.Count, Link: link})
			}
		}
		data.ErrorChart = chart
		if total == 0 {
			data.ErrorSummary = "No errors in this range."
		} else {
			data.ErrorSummary = fmt.Sprintf("%s errors in this range, by %s. The busiest %s was %s with %s errors.",
				formatNumber(total), iv, iv, bucketLabel(iv, peak.Start, multiDay), formatNumber(peak.Count))
		}
	}

	services, err := s.logs.TopErrorServices(ctx, userID, f, topServices)
	if err != nil {
		fail("services", err)
		return
	}
	if len(services) > 0 {
		chart := &chartData{Label: "Errors by service", Unit: "errors", Horizontal: true}
		for _, svc := range services {
			name := svc.Service
			if name == "" {
				name = "(no service)"
			}
			link := errorsLink(svc.Service, svc.Service != "", rangeStart, rangeEnd)
			data.Services = append(data.Services, serviceRow{ServiceErrors: svc, Link: link})
			chart.Labels = append(chart.Labels, name)
			chart.Values = append(chart.Values, svc.Errors)
			chart.Links = append(chart.Links, link)
		}
		data.ServiceChart = chart
	}

	if data.Messages, err = s.logs.TopErrorMessages(ctx, userID, f, topMessages); err != nil {
		fail("messages", err)
		return
	}
	if data.Recent, err = s.logs.RecentErrors(ctx, userID, f, recentErrors); err != nil {
		fail("recent", err)
		return
	}
	s.render(w, r, status, "dashboard.html", "Dashboard", data)
}

func bucketLabel(iv logstore.Interval, t time.Time, multiDay bool) string {
	t = t.UTC()
	switch iv {
	case logstore.Minute:
		if multiDay {
			return t.Format("2 Jan 15:04")
		}
		return t.Format("15:04")
	case logstore.Hour:
		return t.Format("2 Jan 15:00")
	case logstore.Day:
		return t.Format("2 Jan 2006")
	default:
		return t.Format("Jan 2006")
	}
}

// percent formats a 0..1 ratio for display.
func percent(r float64) string { return strconv.FormatFloat(r*100, 'f', 1, 64) + "%" }
