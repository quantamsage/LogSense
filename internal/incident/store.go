package incident

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"logsense/internal/database"
)

// MaxReportsPerInvestigation caps how many reports (the first one plus
// regenerations) one investigation can have, which bounds API spend.
const MaxReportsPerInvestigation = 3

var (
	// ErrNotFound is returned for reports or investigations that do not exist
	// or belong to another user.
	ErrNotFound = errors.New("not found")
	// ErrReportLimit is returned when an investigation already has
	// MaxReportsPerInvestigation reports.
	ErrReportLimit = fmt.Errorf("this investigation already has %d reports, the most allowed", MaxReportsPerInvestigation)
)

// Stored is a saved report.
type Stored struct {
	ID              int64
	UserID          int64
	InvestigationID int64
	// Question is the investigation's first question (for lists).
	Question  string
	Title     string
	Report    Report
	Warnings  []string
	Model     string
	CreatedAt time.Time
}

// Store persists reports. Every query is scoped to a user.
type Store struct {
	db *sql.DB
}

// NewStore returns a Store using db.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// Create stores a report for an investigation owned by userID. The ownership
// check and the per-investigation cap are part of the INSERT itself, so they
// cannot race with another insert.
func (s *Store) Create(ctx context.Context, userID, investigationID int64, r Report, warnings []string, model string, at time.Time) (int64, error) {
	content, err := json.Marshal(r)
	if err != nil {
		return 0, err
	}
	if warnings == nil {
		warnings = []string{}
	}
	warn, err := json.Marshal(warnings)
	if err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, createQuery,
		r.Title, string(content), string(warn), model, database.FormatTime(at),
		investigationID, userID, MaxReportsPerInvestigation)
	if err != nil {
		return 0, fmt.Errorf("create report: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM investigations WHERE id = ? AND user_id = ?)`,
			investigationID, userID).Scan(&exists); err != nil {
			return 0, err
		}
		if !exists {
			return 0, ErrNotFound
		}
		return 0, ErrReportLimit
	}
	return res.LastInsertId()
}

const createQuery = `INSERT INTO incident_reports
		(user_id, investigation_id, title, report_content, warnings, model, created_at)
	SELECT i.user_id, i.id, ?, ?, ?, ?, ?
	FROM investigations i
	WHERE i.id = ? AND i.user_id = ?
	  AND (SELECT COUNT(*) FROM incident_reports r WHERE r.investigation_id = i.id) < ?`

const reportColumns = `r.id, r.user_id, r.investigation_id, i.question, r.title, r.report_content, r.warnings, r.model, r.created_at`

const listQuery = `SELECT ` + reportColumns + `
	FROM incident_reports r JOIN investigations i ON i.id = r.investigation_id
	WHERE r.user_id = ? ORDER BY r.created_at DESC, r.id DESC LIMIT ? OFFSET ?`

const forInvestigationQuery = `SELECT ` + reportColumns + `
	FROM incident_reports r JOIN investigations i ON i.id = r.investigation_id
	WHERE r.investigation_id = ? AND r.user_id = ? ORDER BY r.created_at DESC, r.id DESC`

func scanStored(sc interface{ Scan(...any) error }) (Stored, error) {
	var (
		st               Stored
		content, warning string
		created          string
	)
	if err := sc.Scan(&st.ID, &st.UserID, &st.InvestigationID, &st.Question, &st.Title, &content, &warning, &st.Model, &created); err != nil {
		return Stored{}, err
	}
	if err := json.Unmarshal([]byte(content), &st.Report); err != nil {
		return Stored{}, fmt.Errorf("decode report %d: %w", st.ID, err)
	}
	_ = json.Unmarshal([]byte(warning), &st.Warnings)
	st.CreatedAt, _ = database.ParseTime(created)
	return st, nil
}

// Get returns one report owned by userID.
func (s *Store) Get(ctx context.Context, userID, id int64) (Stored, error) {
	st, err := scanStored(s.db.QueryRowContext(ctx, `SELECT `+reportColumns+`
		FROM incident_reports r JOIN investigations i ON i.id = r.investigation_id
		WHERE r.id = ? AND r.user_id = ?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return Stored{}, ErrNotFound
	}
	return st, err
}

// List returns a page of the user's reports, newest first, and whether more
// follow.
func (s *Store) List(ctx context.Context, userID int64, limit, offset int) ([]Stored, bool, error) {
	if limit <= 0 {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.db.QueryContext(ctx, listQuery, userID, limit+1, offset)
	if err != nil {
		return nil, false, err
	}
	out, err := collect(rows)
	if err != nil {
		return nil, false, err
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

// ForInvestigation returns the reports of an investigation owned by userID,
// newest first.
func (s *Store) ForInvestigation(ctx context.Context, userID, investigationID int64) ([]Stored, error) {
	rows, err := s.db.QueryContext(ctx, forInvestigationQuery, investigationID, userID)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

func collect(rows *sql.Rows) ([]Stored, error) {
	defer rows.Close()
	var out []Stored
	for rows.Next() {
		st, err := scanStored(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}
