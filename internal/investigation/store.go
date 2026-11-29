package investigation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"logsense/internal/database"
)

// ErrNotFound is returned for investigations that do not exist or belong to
// another user.
var ErrNotFound = errors.New("investigation not found")

// Status of an investigation.
type Status string

const (
	StatusRunning    Status = "running"
	StatusCompleted  Status = "completed"
	StatusIncomplete Status = "incomplete"
	StatusFailed     Status = "failed"
)

// Storage caps for the trace.
const (
	maxStoredArguments = 8 << 10
	maxStoredResult    = 64 << 10
	maxStoredText      = 64 << 10
	maxStoredError     = 2000
)

// Investigation is one stored investigation.
type Investigation struct {
	ID            int64
	UserID        int64
	Question      string
	Status        Status
	Result        string
	Meta          ResultMeta
	Model         string
	Error         string
	ToolCallCount int
	CreatedAt     time.Time
	CompletedAt   time.Time
}

// Duration is the run time, or 0 while running.
func (i Investigation) Duration() time.Duration {
	if i.CompletedAt.IsZero() {
		return 0
	}
	return i.CompletedAt.Sub(i.CreatedAt)
}

// ToolCall is one recorded tool execution.
type ToolCall struct {
	Seq             int
	ToolName        string
	Arguments       string // JSON
	Result          string // JSON, "" when the call failed
	ResultBytes     int
	ResultTruncated bool
	Summary         string
	Error           string
	Counted         bool
	Duration        time.Duration
	CreatedAt       time.Time
}

// SQLStore persists investigations in SQLite. Every read is scoped to a user.
type SQLStore struct {
	db *sql.DB
}

// NewSQLStore returns a store using db.
func NewSQLStore(db *sql.DB) *SQLStore { return &SQLStore{db: db} }

// Create inserts a running investigation.
func (s *SQLStore) Create(ctx context.Context, userID int64, question, model string, at time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO investigations (user_id, question, status, model, created_at)
		VALUES (?, ?, ?, ?, ?)`, userID, question, StatusRunning, model, database.FormatTime(at))
	if err != nil {
		return 0, fmt.Errorf("create investigation: %w", err)
	}
	return res.LastInsertId()
}

// RecordToolCall appends one call to the trace and, when counted, increments
// the investigation's tool call count in the same transaction.
func (s *SQLStore) RecordToolCall(ctx context.Context, investigationID int64, c ToolCall) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var result any
	if c.Result != "" {
		result = c.Result
	}
	var errText any
	if c.Error != "" {
		errText = clipText(c.Error, maxStoredError)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO investigation_tool_calls
		(investigation_id, seq, tool_name, arguments, result, result_bytes, result_truncated, summary, error, counted, duration_ms, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		investigationID, c.Seq, clipText(c.ToolName, 100), c.Arguments, result, c.ResultBytes, boolInt(c.ResultTruncated),
		clipText(c.Summary, 500), errText, boolInt(c.Counted), c.Duration.Milliseconds(), database.FormatTime(c.CreatedAt)); err != nil {
		return fmt.Errorf("record tool call: %w", err)
	}
	if c.Counted {
		if _, err := tx.ExecContext(ctx, `UPDATE investigations SET tool_call_count = tool_call_count + 1 WHERE id = ?`, investigationID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Finish records the final state of a running investigation. It does
// nothing if the investigation already finished (e.g. marked interrupted).
func (s *SQLStore) Finish(ctx context.Context, id int64, o Outcome, at time.Time) error {
	meta, err := json.Marshal(o.Meta)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE investigations SET status = ?, result = ?, result_meta = ?, error = ?, completed_at = ?
		WHERE id = ? AND status = ?`,
		o.Status, nullable(clipText(o.Result, maxStoredText)), string(meta), nullable(clipText(o.Error, maxStoredError)),
		database.FormatTime(at), id, StatusRunning)
	return err
}

// MarkInterrupted fails investigations left running by a crash or restart.
func (s *SQLStore) MarkInterrupted(ctx context.Context, at time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE investigations SET status = ?, error = ?, completed_at = ? WHERE status = ?`,
		StatusFailed, "The investigation was interrupted because the server stopped. Ask the question again.",
		database.FormatTime(at), StatusRunning)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

const investigationColumns = `id, user_id, question, status, COALESCE(result, ''), COALESCE(result_meta, ''), model,
	COALESCE(error, ''), tool_call_count, created_at, completed_at`

func scanInvestigation(sc interface{ Scan(...any) error }) (Investigation, error) {
	var (
		inv       Investigation
		meta      string
		created   string
		completed sql.NullString
	)
	if err := sc.Scan(&inv.ID, &inv.UserID, &inv.Question, &inv.Status, &inv.Result, &meta, &inv.Model,
		&inv.Error, &inv.ToolCallCount, &created, &completed); err != nil {
		return Investigation{}, err
	}
	if meta != "" {
		_ = json.Unmarshal([]byte(meta), &inv.Meta)
	}
	inv.CreatedAt, _ = database.ParseTime(created)
	if completed.Valid {
		inv.CompletedAt, _ = database.ParseTime(completed.String)
	}
	return inv, nil
}

// Get returns one investigation owned by userID.
func (s *SQLStore) Get(ctx context.Context, userID, id int64) (Investigation, error) {
	inv, err := scanInvestigation(s.db.QueryRowContext(ctx,
		`SELECT `+investigationColumns+` FROM investigations WHERE id = ? AND user_id = ?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return Investigation{}, ErrNotFound
	}
	return inv, err
}

// List returns the user's investigations, newest first.
func (s *SQLStore) List(ctx context.Context, userID int64, limit int) ([]Investigation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+investigationColumns+` FROM investigations
		WHERE user_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Investigation
	for rows.Next() {
		inv, err := scanInvestigation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// ToolCalls returns the trace of an investigation owned by userID, in order.
func (s *SQLStore) ToolCalls(ctx context.Context, userID, id int64) ([]ToolCall, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.seq, c.tool_name, c.arguments, COALESCE(c.result, ''), c.result_bytes,
			c.result_truncated, c.summary, COALESCE(c.error, ''), c.counted, c.duration_ms, c.created_at
		FROM investigation_tool_calls c JOIN investigations i ON i.id = c.investigation_id
		WHERE c.investigation_id = ? AND i.user_id = ? ORDER BY c.seq`, id, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ToolCall
	for rows.Next() {
		var (
			c       ToolCall
			ms      int64
			created string
		)
		if err := rows.Scan(&c.Seq, &c.ToolName, &c.Arguments, &c.Result, &c.ResultBytes, &c.ResultTruncated,
			&c.Summary, &c.Error, &c.Counted, &ms, &created); err != nil {
			return nil, err
		}
		c.Duration = time.Duration(ms) * time.Millisecond
		c.CreatedAt, _ = database.ParseTime(created)
		out = append(out, c)
	}
	return out, rows.Err()
}

// storedArguments renders model-supplied arguments as valid, bounded JSON.
func storedArguments(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		trimmed = "{}"
	}
	if json.Valid([]byte(trimmed)) && len(trimmed) <= maxStoredArguments {
		return trimmed
	}
	key := "invalid_json"
	if json.Valid([]byte(trimmed)) {
		key = "truncated_arguments"
	}
	b, _ := json.Marshal(map[string]string{key: clipText(trimmed, 2000)})
	return string(b)
}

// storedResult bounds a tool result for the trace.
func storedResult(out json.RawMessage) (string, bool) {
	if len(out) == 0 {
		return "", false
	}
	if len(out) <= maxStoredResult {
		return string(out), false
	}
	b, _ := json.Marshal(map[string]any{"truncated": true, "preview": clipText(string(out), 4000)})
	return string(b), true
}

// clipText shortens s to at most n bytes on a rune boundary.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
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
