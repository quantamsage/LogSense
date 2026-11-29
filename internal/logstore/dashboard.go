package logstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"logsense/internal/database"
)

// Every function here aggregates in SQL; none loads the matching rows.

// DataSpan returns the earliest and latest timestamps among the user's
// entries; ok is false when no entry has a timestamp.
func (s *Store) DataSpan(ctx context.Context, userID int64) (first, last time.Time, ok bool, err error) {
	var lo, hi sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT MIN(timestamp), MAX(timestamp) FROM logs WHERE user_id = ? AND timestamp IS NOT NULL`, userID,
	).Scan(&lo, &hi)
	if err != nil || !lo.Valid {
		return time.Time{}, time.Time{}, false, err
	}
	first, _ = database.ParseTime(lo.String)
	last, _ = database.ParseTime(hi.String)
	return first, last, true, nil
}

// LevelCounts counts entries by severity.
type LevelCounts struct {
	Total, Debug, Info, Warn, Error, Fatal, Unknown int64
	Undated                                         int64 // entries without a timestamp
}

// Errors is ERROR + FATAL.
func (c LevelCounts) Errors() int64 { return c.Error + c.Fatal }

// CountByLevel counts the user's entries matching f by level.
func (s *Store) CountByLevel(ctx context.Context, userID int64, f Filter) (LevelCounts, error) {
	where, args := f.where(userID)
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(l.level, ''), COUNT(*), SUM(l.timestamp IS NULL)
		FROM logs l WHERE `+where+` GROUP BY l.level`, args...)
	if err != nil {
		return LevelCounts{}, fmt.Errorf("count by level: %w", err)
	}
	defer rows.Close()
	var c LevelCounts
	for rows.Next() {
		var (
			level          string
			n, undatedRows int64
		)
		if err := rows.Scan(&level, &n, &undatedRows); err != nil {
			return LevelCounts{}, err
		}
		c.Total += n
		c.Undated += undatedRows
		switch level {
		case "DEBUG":
			c.Debug = n
		case "INFO":
			c.Info = n
		case "WARN":
			c.Warn = n
		case "ERROR":
			c.Error = n
		case "FATAL":
			c.Fatal = n
		default:
			c.Unknown = n
		}
	}
	return c, rows.Err()
}

// Interval is the bucket size of a time series.
type Interval string

const (
	Minute Interval = "minute"
	Hour   Interval = "hour"
	Day    Interval = "day"
	Month  Interval = "month"
)

// maxBuckets bounds a series so a chart stays readable.
const maxBuckets = 180

// ChooseInterval picks the smallest interval that keeps a span within about
// 120 buckets: up to 2 hours by minute, up to 5 days by hour, up to 180 days
// by day, otherwise by month.
func ChooseInterval(span time.Duration) Interval {
	switch {
	case span <= 2*time.Hour:
		return Minute
	case span <= 5*24*time.Hour:
		return Hour
	case span <= 180*24*time.Hour:
		return Day
	default:
		return Month
	}
}

// prefixLen is how many characters of the stored timestamp identify a bucket.
func (iv Interval) prefixLen() int {
	switch iv {
	case Minute:
		return 16 // 2006-01-02T15:04
	case Hour:
		return 13 // 2006-01-02T15
	case Day:
		return 10 // 2006-01-02
	default:
		return 7 // 2006-01
	}
}

// Truncate returns the start of the bucket containing t.
func (iv Interval) Truncate(t time.Time) time.Time {
	t = t.UTC()
	switch iv {
	case Minute:
		return t.Truncate(time.Minute)
	case Hour:
		return t.Truncate(time.Hour)
	case Day:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	default:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
}

// Next returns the start of the bucket after the one starting at t.
func (iv Interval) Next(t time.Time) time.Time {
	switch iv {
	case Minute:
		return t.Add(time.Minute)
	case Hour:
		return t.Add(time.Hour)
	case Day:
		return t.AddDate(0, 0, 1)
	default:
		return t.AddDate(0, 1, 0)
	}
}

// Bucket is one point of a time series.
type Bucket struct {
	Start time.Time
	Count int64
}

// ErrorSeries counts ERROR and FATAL entries per interval between from and
// to (exclusive), including empty buckets so gaps show as zero. f's own
// level filter is replaced by the error levels; its time range is narrowed to
// [from, to).
func (s *Store) ErrorSeries(ctx context.Context, userID int64, f Filter, iv Interval, from, to time.Time) ([]Bucket, error) {
	if !from.Before(to) {
		return nil, nil
	}
	f.Levels = ErrorLevels
	f.Start, f.End = from, to
	where, args := f.where(userID)
	n := iv.prefixLen()
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT substr(l.timestamp, 1, %d) AS bucket, COUNT(*)
		FROM logs l WHERE %s GROUP BY bucket ORDER BY bucket`, n, where), args...)
	if err != nil {
		return nil, fmt.Errorf("error series: %w", err)
	}
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var (
			key string
			c   int64
		)
		if err := rows.Scan(&key, &c); err != nil {
			return nil, err
		}
		counts[key] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []Bucket
	for b := iv.Truncate(from); b.Before(to) && len(out) < maxBuckets; b = iv.Next(b) {
		key := database.FormatTime(b)[:n]
		out = append(out, Bucket{Start: b, Count: counts[key]})
	}
	return out, nil
}

// ServiceErrors is one row of the service error ranking.
type ServiceErrors struct {
	Service string // "" for entries without a service
	Errors  int64
	Total   int64
}

// ErrorRate is the share of the service's entries that are errors (0..1).
func (s ServiceErrors) ErrorRate() float64 {
	if s.Total == 0 {
		return 0
	}
	return float64(s.Errors) / float64(s.Total)
}

// TopErrorServices ranks services by ERROR + FATAL count (ties by name).
// Services without errors are not listed.
func (s *Store) TopErrorServices(ctx context.Context, userID int64, f Filter, limit int) ([]ServiceErrors, error) {
	f.Levels = nil
	where, args := f.where(userID)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(l.service, '') AS svc,
			SUM(l.level IN ('ERROR', 'FATAL')) AS errors, COUNT(*)
		FROM logs l WHERE `+where+`
		GROUP BY svc HAVING errors > 0 ORDER BY errors DESC, svc LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("top error services: %w", err)
	}
	defer rows.Close()
	var out []ServiceErrors
	for rows.Next() {
		var r ServiceErrors
		if err := rows.Scan(&r.Service, &r.Errors, &r.Total); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MessageGroup is a group of error entries with the same message pattern.
type MessageGroup struct {
	Pattern   string
	Example   string // the most recent message in the group
	ExampleID int64  // the ID of that entry
	Count     int64
	Services  []string
	FirstSeen time.Time // zero if no entry in the group has a timestamp
	LastSeen  time.Time // zero if no entry in the group has a timestamp
}

// TopErrorMessages groups ERROR and FATAL entries by normalized message
// pattern, most frequent first (ties by pattern).
func (s *Store) TopErrorMessages(ctx context.Context, userID int64, f Filter, limit int) ([]MessageGroup, error) {
	f.Levels = ErrorLevels
	where, args := f.where(userID)
	args = append(args, limit)
	// Rows from before the pattern column existed fall back to the raw message.
	rows, err := s.db.QueryContext(ctx, `
		WITH errs AS (
			SELECT l.id, l.timestamp, l.message, l.service,
			       COALESCE(l.message_pattern, l.message) AS pattern
			FROM logs l WHERE `+where+`
		),
		groups AS (
			SELECT pattern, COUNT(*) AS n, MIN(timestamp) AS first_seen, MAX(timestamp) AS last_seen
			FROM errs GROUP BY pattern ORDER BY n DESC, pattern LIMIT ?
		)
		SELECT g.pattern, g.n, g.first_seen, g.last_seen,
		       COALESCE((SELECT GROUP_CONCAT(svc, char(31)) FROM (
		           SELECT DISTINCT e.service AS svc FROM errs e
		           WHERE e.pattern = g.pattern AND e.service IS NOT NULL ORDER BY svc)), ''),
		       (SELECT e.message FROM errs e WHERE e.pattern = g.pattern
		        ORDER BY e.timestamp DESC, e.id DESC LIMIT 1),
		       (SELECT e.id FROM errs e WHERE e.pattern = g.pattern
		        ORDER BY e.timestamp DESC, e.id DESC LIMIT 1)
		FROM groups g ORDER BY g.n DESC, g.pattern`, args...)
	if err != nil {
		return nil, fmt.Errorf("top error messages: %w", err)
	}
	defer rows.Close()
	var out []MessageGroup
	for rows.Next() {
		var (
			g        MessageGroup
			first    sql.NullString
			last     sql.NullString
			services string
		)
		if err := rows.Scan(&g.Pattern, &g.Count, &first, &last, &services, &g.Example, &g.ExampleID); err != nil {
			return nil, err
		}
		if first.Valid {
			g.FirstSeen, _ = database.ParseTime(first.String)
		}
		if last.Valid {
			g.LastSeen, _ = database.ParseTime(last.String)
		}
		if services != "" {
			g.Services = strings.Split(services, "")
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// RecentErrors returns the newest ERROR and FATAL entries matching f.
func (s *Store) RecentErrors(ctx context.Context, userID int64, f Filter, limit int) ([]LogRow, error) {
	f.Levels = ErrorLevels
	p, err := s.SearchLogs(ctx, userID, f, PageRequest{Limit: limit})
	return p.Entries, err
}
