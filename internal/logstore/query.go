package logstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"logsense/internal/database"
)

// Levels are the normalized severities, lowest to highest.
var Levels = []string{"DEBUG", "INFO", "WARN", "ERROR", "FATAL"}

// ErrorLevels are the severities counted as errors on the dashboard.
var ErrorLevels = []string{"ERROR", "FATAL"}

const (
	DefaultPageSize = 50
	MaxPageSize     = 200
	MaxQueryLength  = 200
	maxNameLength   = 200
	// Queries shorter than this use LIKE: the trigram index needs 3 characters.
	minIndexedQuery = 3
)

// ErrInvalidFilter wraps every filter validation failure; the message is safe
// to show to users.
var ErrInvalidFilter = errors.New("invalid filter")

// Filter selects log entries. It is shared by the explorer, the dashboard and
// (later) the AI investigation tools, so every caller gets the same validation
// and the same parameterized SQL. Zero values mean "no restriction".
type Filter struct {
	Query     string   // case-insensitive substring of the message or raw line
	Levels    []string // any of Levels
	Service   string   // exact match
	Component string   // exact match
	UploadID  int64
	Start     time.Time // inclusive
	End       time.Time // exclusive
}

// Normalize trims and validates the filter and returns the cleaned copy.
func (f Filter) Normalize() (Filter, error) {
	out := Filter{
		Query:     strings.TrimSpace(f.Query),
		Service:   strings.TrimSpace(f.Service),
		Component: strings.TrimSpace(f.Component),
		UploadID:  f.UploadID,
		Start:     f.Start.UTC(),
		End:       f.End.UTC(),
	}
	if f.Start.IsZero() {
		out.Start = time.Time{}
	}
	if f.End.IsZero() {
		out.End = time.Time{}
	}
	var problems []string
	if utf8.RuneCountInString(out.Query) > MaxQueryLength {
		problems = append(problems, fmt.Sprintf("search text must be at most %d characters", MaxQueryLength))
	}
	if strings.ContainsRune(out.Query, 0) {
		problems = append(problems, "search text contains an invalid character")
	}
	if len(out.Service) > maxNameLength || len(out.Component) > maxNameLength {
		problems = append(problems, "service and component names must be at most 200 characters")
	}
	if out.UploadID < 0 {
		problems = append(problems, "upload must be a positive number")
	}
	seen := map[string]bool{}
	for _, raw := range f.Levels {
		lvl := strings.ToUpper(strings.TrimSpace(raw))
		if lvl == "" || seen[lvl] {
			continue
		}
		if !isLevel(lvl) {
			problems = append(problems, fmt.Sprintf("unknown level %q", raw))
			continue
		}
		seen[lvl] = true
	}
	for _, lvl := range Levels { // canonical order
		if seen[lvl] {
			out.Levels = append(out.Levels, lvl)
		}
	}
	if len(out.Levels) == len(Levels) {
		out.Levels = nil // every level selected: same as no restriction
	}
	if !out.Start.IsZero() && !out.End.IsZero() && !out.Start.Before(out.End) {
		problems = append(problems, "the start of the time range must be before its end")
	}
	if len(problems) > 0 {
		return Filter{}, fmt.Errorf("%w: %s", ErrInvalidFilter, strings.Join(problems, "; "))
	}
	return out, nil
}

func isLevel(s string) bool {
	for _, l := range Levels {
		if l == s {
			return true
		}
	}
	return false
}

// HasTimeRange reports whether the filter restricts timestamps. Entries
// without a timestamp never match a time range.
func (f Filter) HasTimeRange() bool { return !f.Start.IsZero() || !f.End.IsZero() }

// where returns the WHERE clause (without the keyword) and its arguments for
// rows of logs aliased as l. Only placeholders carry user input.
func (f Filter) where(userID int64) (string, []any) {
	clauses := []string{"l.user_id = ?"}
	args := []any{userID}

	if f.Query != "" {
		if utf8.RuneCountInString(f.Query) >= minIndexedQuery {
			clauses = append(clauses, "l.id IN (SELECT rowid FROM logs_fts WHERE logs_fts MATCH ?)")
			args = append(args, ftsPhrase(f.Query))
		} else {
			like := "%" + escapeLike(f.Query) + "%"
			clauses = append(clauses, `(l.message LIKE ? ESCAPE '\' OR l.raw_content LIKE ? ESCAPE '\')`)
			args = append(args, like, like)
		}
	}
	if len(f.Levels) > 0 {
		clauses = append(clauses, "l.level IN ("+placeholders(len(f.Levels))+")")
		for _, l := range f.Levels {
			args = append(args, l)
		}
	}
	if f.Service != "" {
		clauses = append(clauses, "l.service = ?")
		args = append(args, f.Service)
	}
	if f.Component != "" {
		clauses = append(clauses, "l.component = ?")
		args = append(args, f.Component)
	}
	if f.UploadID > 0 {
		clauses = append(clauses, "l.upload_id = ?")
		args = append(args, f.UploadID)
	}
	if !f.Start.IsZero() {
		clauses = append(clauses, "l.timestamp >= ?")
		args = append(args, database.FormatTime(f.Start))
	}
	if !f.End.IsZero() {
		clauses = append(clauses, "l.timestamp < ?")
		args = append(args, database.FormatTime(f.End))
	}
	return strings.Join(clauses, " AND "), args
}

// ftsPhrase turns user text into a single FTS5 string literal, so operators
// such as AND, NEAR, *, - or column filters in the input are matched literally.
// With the trigram tokenizer a phrase is a substring match.
func ftsPhrase(q string) string {
	return `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
}

// escapeLike escapes LIKE wildcards so % and _ in the input match literally.
func escapeLike(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(q)
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// ------------------------------------------------------------------ entries

// LogEntry is a stored log record with every field.
type LogEntry struct {
	LogRow
	UploadID   int64
	Filename   string
	RawContent string
}

const rowColumns = `l.id, l.line_number, l.timestamp, COALESCE(l.level, ''), l.message,
	COALESCE(l.service, ''), COALESCE(l.component, ''), COALESCE(l.source, ''), l.structured`

func scanRow(sc interface{ Scan(...any) error }, extra ...any) (LogRow, error) {
	var (
		r  LogRow
		ts sql.NullString
	)
	dest := append([]any{&r.ID, &r.LineNumber, &ts, &r.Level, &r.Message, &r.Service, &r.Component,
		&r.Source, &r.Structured}, extra...)
	if err := sc.Scan(dest...); err != nil {
		return LogRow{}, err
	}
	if ts.Valid {
		r.Timestamp, _ = database.ParseTime(ts.String)
	}
	return r, nil
}

// GetLog returns one entry if it belongs to userID.
func (s *Store) GetLog(ctx context.Context, userID, logID int64) (LogEntry, error) {
	var e LogEntry
	row := s.db.QueryRowContext(ctx, `SELECT `+rowColumns+`, l.upload_id, u.filename, l.raw_content
		FROM logs l JOIN log_uploads u ON u.id = l.upload_id
		WHERE l.id = ? AND l.user_id = ?`, logID, userID)
	r, err := scanRow(row, &e.UploadID, &e.Filename, &e.RawContent)
	if errors.Is(err, sql.ErrNoRows) {
		return LogEntry{}, ErrNotFound
	}
	if err != nil {
		return LogEntry{}, err
	}
	e.LogRow = r
	return e, nil
}

// ------------------------------------------------------------------ pagination

// Cursor marks a position in (timestamp, id) order. A zero Timestamp means the
// entry has none: such entries sort before every dated entry, i.e. they come
// last when browsing newest first.
type Cursor struct {
	Timestamp time.Time
	ID        int64
}

// String encodes the cursor for URLs: "<timestamp>_<id>", "-" for no timestamp.
func (c Cursor) String() string {
	ts := "-"
	if !c.Timestamp.IsZero() {
		ts = database.FormatTime(c.Timestamp)
	}
	return ts + "_" + strconv.FormatInt(c.ID, 10)
}

// ParseCursor decodes Cursor.String output.
func ParseCursor(s string) (Cursor, error) {
	tsPart, idPart, ok := strings.Cut(s, "_")
	id, err := strconv.ParseInt(idPart, 10, 64)
	if !ok || err != nil || id <= 0 {
		return Cursor{}, fmt.Errorf("%w: invalid page position", ErrInvalidFilter)
	}
	c := Cursor{ID: id}
	if tsPart != "-" {
		c.Timestamp, err = database.ParseTime(tsPart)
		if err != nil {
			return Cursor{}, fmt.Errorf("%w: invalid page position", ErrInvalidFilter)
		}
	}
	return c, nil
}

func cursorOf(r LogRow) Cursor { return Cursor{Timestamp: r.Timestamp, ID: r.ID} }

// PageRequest selects one page of results.
type PageRequest struct {
	Limit int  // clamped to 1..MaxPageSize (default DefaultPageSize)
	Asc   bool // oldest first; default newest first
	// At most one of After and Before: the page continues after (older than,
	// when newest first) or before the given position.
	After  *Cursor
	Before *Cursor
}

// Page is one page of entries in display order.
type Page struct {
	Entries []LogRow
	HasMore bool // entries exist after the last one
	HasPrev bool // entries exist before the first one
}

// First and Last return the page boundaries as cursors.
func (p Page) First() Cursor { return cursorOf(p.Entries[0]) }
func (p Page) Last() Cursor  { return cursorOf(p.Entries[len(p.Entries)-1]) }

// SearchLogs returns one page of the user's entries matching f, ordered by
// (timestamp, id) with keyset pagination, so pages stay stable and fast even
// deep into large result sets. f must be normalized.
func (s *Store) SearchLogs(ctx context.Context, userID int64, f Filter, req PageRequest) (Page, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultPageSize
	}
	if limit > MaxPageSize {
		limit = MaxPageSize
	}
	if req.After != nil && req.Before != nil {
		return Page{}, fmt.Errorf("%w: both after and before given", ErrInvalidFilter)
	}

	where, args := f.where(userID)
	// Walking backwards (Before) queries in reverse order, then flips.
	asc := req.Asc
	cursor := req.After
	if req.Before != nil {
		asc = !asc
		cursor = req.Before
	}
	if cursor != nil {
		clause, cargs := keysetAfter(*cursor, asc)
		where += " AND " + clause
		args = append(args, cargs...)
	}
	dir := "DESC"
	if asc {
		dir = "ASC"
	}
	query := `SELECT ` + rowColumns + ` FROM logs l WHERE ` + where +
		` ORDER BY l.timestamp ` + dir + `, l.id ` + dir + ` LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return Page{}, fmt.Errorf("search logs: %w", err)
	}
	defer rows.Close()
	var entries []LogRow
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return Page{}, err
		}
		entries = append(entries, r)
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}

	more := len(entries) > limit
	if more {
		entries = entries[:limit]
	}
	page := Page{Entries: entries}
	if req.Before != nil {
		for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
			entries[i], entries[j] = entries[j], entries[i]
		}
		page.HasPrev = more
		page.HasMore = true // we came from a later page
	} else {
		page.HasMore = more
		page.HasPrev = req.After != nil
	}
	return page, nil
}

// keysetAfter returns the condition for rows strictly after c in (timestamp,
// id) order, ascending or descending. NULL timestamps compare lower than every
// timestamp, matching SQLite's ORDER BY, so the (user_id, timestamp) indexes
// (which include the rowid) serve both the filter and the ordering.
func keysetAfter(c Cursor, asc bool) (string, []any) {
	if c.Timestamp.IsZero() {
		if asc {
			return "(l.timestamp IS NOT NULL OR l.id > ?)", []any{c.ID}
		}
		return "(l.timestamp IS NULL AND l.id < ?)", []any{c.ID}
	}
	ts := database.FormatTime(c.Timestamp)
	if asc {
		return "(l.timestamp > ? OR (l.timestamp = ? AND l.id > ?))", []any{ts, ts, c.ID}
	}
	return "(l.timestamp < ? OR l.timestamp IS NULL OR (l.timestamp = ? AND l.id < ?))", []any{ts, ts, c.ID}
}

// CountLogs counts the user's entries matching f.
func (s *Store) CountLogs(ctx context.Context, userID int64, f Filter) (int64, error) {
	where, args := f.where(userID)
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM logs l WHERE `+where, args...).Scan(&n)
	return n, err
}

// ------------------------------------------------------------------ context

// Surrounding returns up to n entries before and after e in time order (all
// services, or only e's service). Entries without a timestamp have no time
// position, so their neighbours are the adjacent lines of the same upload.
func (s *Store) Surrounding(ctx context.Context, userID int64, e LogEntry, sameService bool, n int) (before, after []LogRow, err error) {
	if e.Timestamp.IsZero() {
		return s.adjacentLines(ctx, userID, e, n)
	}
	f := Filter{}
	if sameService && e.Service != "" {
		f.Service = e.Service
	}
	c := cursorOf(e.LogRow)
	prev, err := s.SearchLogs(ctx, userID, f, PageRequest{Limit: n, Asc: true, Before: &c})
	if err != nil {
		return nil, nil, err
	}
	next, err := s.SearchLogs(ctx, userID, f, PageRequest{Limit: n, Asc: true, After: &c})
	if err != nil {
		return nil, nil, err
	}
	// Undated entries sort first in ascending order; they are not "before" e in time.
	for _, r := range prev.Entries {
		if !r.Timestamp.IsZero() {
			before = append(before, r)
		}
	}
	return before, next.Entries, nil
}

func (s *Store) adjacentLines(ctx context.Context, userID int64, e LogEntry, n int) (before, after []LogRow, err error) {
	query := func(cond, order string) ([]LogRow, error) {
		rows, err := s.db.QueryContext(ctx, `SELECT `+rowColumns+` FROM logs l
			WHERE l.user_id = ? AND l.upload_id = ? AND `+cond+` ORDER BY l.line_number `+order+`, l.id `+order+` LIMIT ?`,
			userID, e.UploadID, e.LineNumber, n)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []LogRow
		for rows.Next() {
			r, err := scanRow(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	}
	if before, err = query("l.line_number < ?", "DESC"); err != nil {
		return nil, nil, err
	}
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}
	after, err = query("l.line_number > ?", "ASC")
	return before, after, err
}

// ------------------------------------------------------------------ facets

// maxDistinctValues caps service/component dropdowns.
const maxDistinctValues = 500

// Services returns the user's distinct service names, sorted.
func (s *Store) Services(ctx context.Context, userID int64) ([]string, error) {
	return s.distinct(ctx, `SELECT DISTINCT service FROM logs WHERE user_id = ? AND service IS NOT NULL ORDER BY service LIMIT ?`, userID)
}

// Components returns the user's distinct component names, sorted.
func (s *Store) Components(ctx context.Context, userID int64) ([]string, error) {
	return s.distinct(ctx, `SELECT DISTINCT component FROM logs WHERE user_id = ? AND component IS NOT NULL ORDER BY component LIMIT ?`, userID)
}

func (s *Store) distinct(ctx context.Context, query string, userID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query, userID, maxDistinctValues)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// maxIDsPerQuery bounds the placeholders of one IN (...) lookup.
const maxIDsPerQuery = 500

// EntriesByID returns the entries among ids that exist and belong to userID,
// keyed by ID. Missing and other users' IDs are simply absent, so callers can
// tell which cited entries no longer exist (for example after their upload
// was deleted).
func (s *Store) EntriesByID(ctx context.Context, userID int64, ids []int64) (map[int64]LogRow, error) {
	out := map[int64]LogRow{}
	seen := map[int64]bool{}
	var uniq []int64
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	for len(uniq) > 0 {
		n := min(len(uniq), maxIDsPerQuery)
		chunk := uniq[:n]
		uniq = uniq[n:]
		args := make([]any, 0, n+1)
		args = append(args, userID)
		for _, id := range chunk {
			args = append(args, id)
		}
		// "+l.user_id" keeps the planner from walking the user's whole
		// (user_id, ...) index: the IDs go straight to the primary key and
		// the owner is checked on each row found.
		rows, err := s.db.QueryContext(ctx, `SELECT `+rowColumns+` FROM logs l
			WHERE +l.user_id = ? AND l.id IN (`+placeholders(n)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r, err := scanRow(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[r.ID] = r
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
