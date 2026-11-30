// Package logstore is the database access layer for uploads, log entries and
// parse errors. Every read is scoped to a user ID.
package logstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"logsense/internal/database"
	"logsense/internal/ingest"
)

// ErrNotFound is returned when a record does not exist or belongs to another user.
var ErrNotFound = errors.New("not found")

// Store implements ingest.Store and the read queries used by the web layer.
type Store struct {
	db *sql.DB
}

// New creates a Store.
func New(db *sql.DB) *Store { return &Store{db: db} }

// Upload is one row of log_uploads.
type Upload struct {
	ID                  int64
	UserID              int64
	Filename            string
	Format              string
	SizeBytes           int64
	TotalRecords        int
	SuccessfulRecords   int
	FailedRecords       int
	UnstructuredRecords int
	Status              string
	ErrorMessage        string
	UploadedAt          time.Time
	CompletedAt         time.Time // zero while processing
}

// Duration is the processing time, or 0 while still processing.
func (u Upload) Duration() time.Duration {
	if u.CompletedAt.IsZero() {
		return 0
	}
	return u.CompletedAt.Sub(u.UploadedAt)
}

// ParseError is one row of parse_errors.
type ParseError struct {
	LineNumber int
	Reason     string
	RawExcerpt string
}

// LogRow is a stored log entry as shown in previews.
type LogRow struct {
	ID         int64
	LineNumber int
	Timestamp  time.Time
	Level      string
	Message    string
	Service    string
	Component  string
	Source     string
	Structured bool
}

// Counts summarizes a user's data for the dashboard.
type Counts struct {
	Uploads       int64
	Records       int64
	FailedRecords int64
}

// CreateUpload inserts a new upload in the processing state.
func (s *Store) CreateUpload(ctx context.Context, userID int64, filename, format string, at time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO log_uploads (user_id, filename, format, status, uploaded_at) VALUES (?, ?, ?, ?, ?)`,
		userID, filename, format, ingest.StatusProcessing, database.FormatTime(at))
	if err != nil {
		return 0, fmt.Errorf("create upload: %w", err)
	}
	return res.LastInsertId()
}

// WriteBatch stores a batch of entries and failures and updates the upload's
// counters in a single transaction, so counts always match stored rows.
func (s *Store) WriteBatch(ctx context.Context, uploadID, userID int64, b ingest.Batch, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	created := database.FormatTime(at)
	if len(b.Entries) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO logs
			(upload_id, user_id, line_number, timestamp, level, message, message_pattern, service, component, source, raw_content, structured, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, e := range b.Entries {
			var ts any
			if !e.Timestamp.IsZero() {
				ts = database.FormatTime(e.Timestamp)
			}
			if _, err := stmt.ExecContext(ctx, uploadID, userID, e.LineNumber, ts, nullable(e.Level),
				e.Message, MessagePattern(e.Message), nullable(e.Service), nullable(e.Component), nullable(e.Source),
				e.Raw, boolInt(e.Structured), created); err != nil {
				return fmt.Errorf("insert log line %d: %w", e.LineNumber, err)
			}
		}
	}
	if len(b.Failures) > 0 {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO parse_errors (upload_id, line_number, reason, raw_excerpt) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, f := range b.Failures {
			if _, err := stmt.ExecContext(ctx, uploadID, f.LineNumber, f.Reason, f.Excerpt); err != nil {
				return fmt.Errorf("insert parse error: %w", err)
			}
		}
	}

	unstructured := 0
	for _, e := range b.Entries {
		if !e.Structured {
			unstructured++
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE log_uploads SET
			total_records = total_records + ?,
			successful_records = successful_records + ?,
			failed_records = failed_records + ?,
			unstructured_records = unstructured_records + ?
		WHERE id = ?`,
		len(b.Entries)+b.Failed, len(b.Entries), b.Failed, unstructured, uploadID); err != nil {
		return fmt.Errorf("update upload counts: %w", err)
	}
	return tx.Commit()
}

// ErrUploadProcessing is returned when deleting an upload that is still
// being processed.
var ErrUploadProcessing = errors.New("this upload is still being processed; wait for it to finish before deleting it")

// DeleteUpload deletes an upload owned by userID together with its log
// entries and parse errors (ON DELETE CASCADE; the search index follows
// through its delete trigger). It returns how many log entries were removed.
// Investigations and reports that cite those entries are kept and show the
// citations as unknown.
func (s *Store) DeleteUpload(ctx context.Context, userID, uploadID int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	var status string
	var stored int64
	err = tx.QueryRowContext(ctx, `SELECT status, successful_records FROM log_uploads WHERE id = ? AND user_id = ?`,
		uploadID, userID).Scan(&status, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if status == ingest.StatusProcessing {
		return 0, ErrUploadProcessing
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM log_uploads WHERE id = ? AND user_id = ?`, uploadID, userID); err != nil {
		return 0, fmt.Errorf("delete upload: %w", err)
	}
	return stored, tx.Commit()
}

// DiscardRecords deletes everything stored for an upload and resets its counts.
func (s *Store) DiscardRecords(ctx context.Context, uploadID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, q := range []string{
		`DELETE FROM logs WHERE upload_id = ?`,
		`DELETE FROM parse_errors WHERE upload_id = ?`,
		`UPDATE log_uploads SET total_records = 0, successful_records = 0, failed_records = 0,
			unstructured_records = 0 WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, uploadID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FinishUpload records the final status of an upload.
func (s *Store) FinishUpload(ctx context.Context, uploadID int64, status, message string, sizeBytes int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE log_uploads SET status = ?, error_message = ?, size_bytes = ?, completed_at = ? WHERE id = ?`,
		status, nullable(message), sizeBytes, database.FormatTime(at), uploadID)
	return err
}

// MarkInterrupted fails uploads left in the processing state, e.g. by a crash
// or restart mid-upload. Their partial records are discarded.
func (s *Store) MarkInterrupted(ctx context.Context, at time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM log_uploads WHERE status = ?`, ingest.StatusProcessing)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := s.DiscardRecords(ctx, id); err != nil {
			return 0, err
		}
		if err := s.FinishUpload(ctx, id, ingest.StatusFailed,
			"Processing was interrupted by a server restart. No records were stored; upload the file again.", 0, at); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

const uploadColumns = `id, user_id, filename, format, size_bytes, total_records, successful_records,
	failed_records, unstructured_records, status, COALESCE(error_message, ''), uploaded_at, completed_at`

func scanUpload(sc interface{ Scan(...any) error }) (Upload, error) {
	var (
		u         Upload
		uploaded  string
		completed sql.NullString
	)
	err := sc.Scan(&u.ID, &u.UserID, &u.Filename, &u.Format, &u.SizeBytes, &u.TotalRecords,
		&u.SuccessfulRecords, &u.FailedRecords, &u.UnstructuredRecords, &u.Status, &u.ErrorMessage,
		&uploaded, &completed)
	if err != nil {
		return Upload{}, err
	}
	u.UploadedAt, _ = database.ParseTime(uploaded)
	if completed.Valid {
		u.CompletedAt, _ = database.ParseTime(completed.String)
	}
	return u, nil
}

// ListUploads returns a user's uploads, newest first.
func (s *Store) ListUploads(ctx context.Context, userID int64, limit int) ([]Upload, error) {
	return s.ListUploadsPage(ctx, userID, limit, 0)
}

// ListUploadsPage returns up to limit uploads, newest first, after skipping
// offset.
func (s *Store) ListUploadsPage(ctx context.Context, userID int64, limit, offset int) ([]Upload, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+uploadColumns+` FROM log_uploads WHERE user_id = ? ORDER BY uploaded_at DESC, id DESC LIMIT ? OFFSET ?`,
		userID, limit, max(offset, 0))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Upload
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetUpload returns one upload if it belongs to userID.
func (s *Store) GetUpload(ctx context.Context, userID, uploadID int64) (Upload, error) {
	u, err := scanUpload(s.db.QueryRowContext(ctx,
		`SELECT `+uploadColumns+` FROM log_uploads WHERE id = ? AND user_id = ?`, uploadID, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return Upload{}, ErrNotFound
	}
	return u, err
}

// ParseErrors returns stored parse errors for an upload owned by userID, in
// line order, plus the number stored in total.
func (s *Store) ParseErrors(ctx context.Context, userID, uploadID int64, limit, offset int) ([]ParseError, int, error) {
	var total int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM parse_errors pe
		JOIN log_uploads u ON u.id = pe.upload_id
		WHERE pe.upload_id = ? AND u.user_id = ?`, uploadID, userID).Scan(&total)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT pe.line_number, pe.reason, pe.raw_excerpt FROM parse_errors pe
		JOIN log_uploads u ON u.id = pe.upload_id
		WHERE pe.upload_id = ? AND u.user_id = ?
		ORDER BY pe.line_number, pe.id LIMIT ? OFFSET ?`, uploadID, userID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []ParseError
	for rows.Next() {
		var pe ParseError
		if err := rows.Scan(&pe.LineNumber, &pe.Reason, &pe.RawExcerpt); err != nil {
			return nil, 0, err
		}
		out = append(out, pe)
	}
	return out, total, rows.Err()
}

// PreviewLogs returns the first stored entries of an upload owned by userID.
func (s *Store) PreviewLogs(ctx context.Context, userID, uploadID int64, limit int) ([]LogRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, line_number, timestamp, COALESCE(level, ''), message,
			COALESCE(service, ''), COALESCE(component, ''), COALESCE(source, ''), structured
		FROM logs WHERE upload_id = ? AND user_id = ? ORDER BY line_number LIMIT ?`, uploadID, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogRow
	for rows.Next() {
		var (
			r  LogRow
			ts sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.LineNumber, &ts, &r.Level, &r.Message, &r.Service, &r.Component,
			&r.Source, &r.Structured); err != nil {
			return nil, err
		}
		if ts.Valid {
			r.Timestamp, _ = database.ParseTime(ts.String)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UserCounts returns upload and record totals for one user.
func (s *Store) UserCounts(ctx context.Context, userID int64) (Counts, error) {
	var c Counts
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(successful_records), 0),
			COALESCE(SUM(failed_records), 0)
		FROM log_uploads WHERE user_id = ?`, userID).Scan(&c.Uploads, &c.Records, &c.FailedRecords)
	return c, err
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
