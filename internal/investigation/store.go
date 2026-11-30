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

// MaxTurns bounds the questions (the original plus follow-ups) in one
// investigation, which also bounds the context carried into each turn.
const MaxTurns = 10

var (
	// ErrNotFound is returned for investigations that do not exist or belong
	// to another user.
	ErrNotFound = errors.New("investigation not found")
	// ErrStillRunning is returned when a follow-up is asked while the
	// investigation's latest turn is still running.
	ErrStillRunning = errors.New("this investigation is still answering; wait for the current answer before asking a follow-up")
	// ErrTooManyTurns is returned when an investigation has MaxTurns turns.
	ErrTooManyTurns = fmt.Errorf("an investigation holds at most %d questions; start a new investigation", MaxTurns)
)

// Status of an investigation or turn.
type Status string

const (
	StatusRunning    Status = "running"
	StatusCompleted  Status = "completed"
	StatusIncomplete Status = "incomplete"
	StatusFailed     Status = "failed"
)

// ParseStatus returns the status named s, or "" if s is not a status.
func ParseStatus(s string) Status {
	switch st := Status(s); st {
	case StatusRunning, StatusCompleted, StatusIncomplete, StatusFailed:
		return st
	}
	return ""
}

// Storage caps for the trace.
const (
	maxStoredArguments = 8 << 10
	maxStoredResult    = 64 << 10
	maxStoredText      = 64 << 10
	maxStoredError     = 2000
)

// Investigation is one stored investigation. It keeps the first question and
// mirrors the status, analysis and error of its latest turn.
type Investigation struct {
	ID            int64
	UserID        int64
	Question      string
	Status        Status
	Result        string
	Meta          ResultMeta
	Model         string
	Error         string
	ToolCallCount int // across all turns
	TurnCount     int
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

// Turn is one question of an investigation and its answer.
type Turn struct {
	ID              int64
	InvestigationID int64
	Number          int
	Question        string
	Status          Status
	Result          string
	Meta            ResultMeta
	Error           string
	ToolCallCount   int
	CreatedAt       time.Time
	CompletedAt     time.Time
}

// Duration is the run time of the turn, or 0 while running.
func (t Turn) Duration() time.Duration {
	if t.CompletedAt.IsZero() {
		return 0
	}
	return t.CompletedAt.Sub(t.CreatedAt)
}

// ToolCall is one recorded tool execution.
type ToolCall struct {
	// TurnID is the turn that made the call (0 when not stored per turn).
	TurnID          int64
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

// Create inserts a running investigation and its first turn.
func (s *SQLStore) Create(ctx context.Context, userID int64, question, model string, at time.Time) (id, turnID int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.ExecContext(ctx, `INSERT INTO investigations (user_id, question, status, model, created_at)
		VALUES (?, ?, ?, ?, ?)`, userID, question, StatusRunning, model, database.FormatTime(at))
	if err != nil {
		return 0, 0, fmt.Errorf("create investigation: %w", err)
	}
	if id, err = res.LastInsertId(); err != nil {
		return 0, 0, err
	}
	if turnID, err = insertTurn(ctx, tx, id, 1, question, at); err != nil {
		return 0, 0, err
	}
	return id, turnID, tx.Commit()
}

func insertTurn(ctx context.Context, tx *sql.Tx, invID int64, number int, question string, at time.Time) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO investigation_turns (investigation_id, turn_number, question, status, created_at)
		VALUES (?, ?, ?, ?, ?)`, invID, number, question, StatusRunning, database.FormatTime(at))
	if err != nil {
		return 0, fmt.Errorf("create turn: %w", err)
	}
	return res.LastInsertId()
}

// AddTurn starts a follow-up question in an investigation owned by userID.
// The investigation must not be running and must hold fewer than MaxTurns
// turns. It marks the investigation running and returns the new turn.
func (s *SQLStore) AddTurn(ctx context.Context, userID, invID int64, question string, at time.Time) (turnID int64, number int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	var status Status
	err = tx.QueryRowContext(ctx, `SELECT status FROM investigations WHERE id = ? AND user_id = ?`, invID, userID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, ErrNotFound
	}
	if err != nil {
		return 0, 0, err
	}
	if status == StatusRunning {
		return 0, 0, ErrStillRunning
	}
	var turns int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(turn_number), 0) FROM investigation_turns WHERE investigation_id = ?`,
		invID).Scan(&turns); err != nil {
		return 0, 0, err
	}
	if turns >= MaxTurns {
		return 0, 0, ErrTooManyTurns
	}
	if _, err := tx.ExecContext(ctx, `UPDATE investigations SET status = ?, error = NULL, completed_at = NULL WHERE id = ?`,
		StatusRunning, invID); err != nil {
		return 0, 0, err
	}
	number = turns + 1
	if turnID, err = insertTurn(ctx, tx, invID, number, question, at); err != nil {
		return 0, 0, err
	}
	return turnID, number, tx.Commit()
}

// NextSeq returns the sequence number for the next tool call of an
// investigation; sequence numbers run across all of its turns.
func (s *SQLStore) NextSeq(ctx context.Context, invID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM investigation_tool_calls WHERE investigation_id = ?`,
		invID).Scan(&n)
	return n + 1, err
}

// RecordToolCall appends one call to the trace and, when counted, increments
// the investigation's and the turn's tool call counts in the same
// transaction.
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
		(investigation_id, turn_id, seq, tool_name, arguments, result, result_bytes, result_truncated, summary, error, counted, duration_ms, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		investigationID, nullableID(c.TurnID), c.Seq, clipText(c.ToolName, 100), c.Arguments, result, c.ResultBytes, boolInt(c.ResultTruncated),
		clipText(c.Summary, 500), errText, boolInt(c.Counted), c.Duration.Milliseconds(), database.FormatTime(c.CreatedAt)); err != nil {
		return fmt.Errorf("record tool call: %w", err)
	}
	if c.Counted {
		if _, err := tx.ExecContext(ctx, `UPDATE investigations SET tool_call_count = tool_call_count + 1 WHERE id = ?`, investigationID); err != nil {
			return err
		}
		if c.TurnID > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE investigation_turns SET tool_call_count = tool_call_count + 1
				WHERE id = ? AND investigation_id = ?`, c.TurnID, investigationID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Finish records the final state of a running turn and mirrors it on the
// investigation. It does nothing to rows that already finished (e.g. marked
// interrupted). With turnID 0 only the investigation is updated.
func (s *SQLStore) Finish(ctx context.Context, id, turnID int64, o Outcome, at time.Time) error {
	meta, err := json.Marshal(o.Meta)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	vals := []any{o.Status, nullable(clipText(o.Result, maxStoredText)), string(meta), nullable(clipText(o.Error, maxStoredError)),
		database.FormatTime(at)}
	if turnID > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE investigation_turns SET status = ?, result = ?, result_meta = ?, error = ?, completed_at = ?
			WHERE id = ? AND investigation_id = ? AND status = ?`, append(vals, turnID, id, StatusRunning)...); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE investigations SET status = ?, result = ?, result_meta = ?, error = ?, completed_at = ?
		WHERE id = ? AND status = ?`, append(vals, id, StatusRunning)...); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkInterrupted fails investigations and turns left running by a crash or
// restart, returning the number of investigations affected.
func (s *SQLStore) MarkInterrupted(ctx context.Context, at time.Time) (int, error) {
	const msg = "The investigation was interrupted because the server stopped. Ask the question again."
	if _, err := s.db.ExecContext(ctx, `UPDATE investigation_turns SET status = ?, error = ?, completed_at = ? WHERE status = ?`,
		StatusFailed, msg, database.FormatTime(at), StatusRunning); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE investigations SET status = ?, error = ?, completed_at = ? WHERE status = ?`,
		StatusFailed, msg, database.FormatTime(at), StatusRunning)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

const investigationColumns = `i.id, i.user_id, i.question, i.status, COALESCE(i.result, ''), COALESCE(i.result_meta, ''), i.model,
	COALESCE(i.error, ''), i.tool_call_count,
	(SELECT COUNT(*) FROM investigation_turns t WHERE t.investigation_id = i.id), i.created_at, i.completed_at`

func scanInvestigation(sc interface{ Scan(...any) error }) (Investigation, error) {
	var (
		inv       Investigation
		meta      string
		created   string
		completed sql.NullString
	)
	if err := sc.Scan(&inv.ID, &inv.UserID, &inv.Question, &inv.Status, &inv.Result, &meta, &inv.Model,
		&inv.Error, &inv.ToolCallCount, &inv.TurnCount, &created, &completed); err != nil {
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
		`SELECT `+investigationColumns+` FROM investigations i WHERE i.id = ? AND i.user_id = ?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return Investigation{}, ErrNotFound
	}
	return inv, err
}

// ListOptions filters the investigation history.
type ListOptions struct {
	// Query matches any question of the investigation (case-insensitive
	// substring).
	Query string
	// Status matches the investigation's current status ("" for any).
	Status Status
	Limit  int
	// Offset skips that many investigations (pagination).
	Offset int
}

// List returns the user's investigations, newest first.
func (s *SQLStore) List(ctx context.Context, userID int64, opts ListOptions) ([]Investigation, error) {
	query, args := listQuery(userID, opts)
	rows, err := s.db.QueryContext(ctx, query, args...)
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

// listQuery builds the history query (also checked by the query plan test).
func listQuery(userID int64, opts ListOptions) (string, []any) {
	where := `i.user_id = ?`
	args := []any{userID}
	if opts.Status != "" {
		where += ` AND i.status = ?`
		args = append(args, opts.Status)
	}
	if q := strings.TrimSpace(opts.Query); q != "" {
		where += ` AND EXISTS (SELECT 1 FROM investigation_turns t WHERE t.investigation_id = i.id AND t.question LIKE ? ESCAPE '\')`
		args = append(args, "%"+escapeLike(q)+"%")
	}
	if opts.Limit <= 0 {
		opts.Limit = 50
	}
	args = append(args, opts.Limit, max(opts.Offset, 0))
	return `SELECT ` + investigationColumns + ` FROM investigations i
		WHERE ` + where + ` ORDER BY i.created_at DESC, i.id DESC LIMIT ? OFFSET ?`, args
}

const turnsQuery = `SELECT t.id, t.investigation_id, t.turn_number, t.question, t.status,
		COALESCE(t.result, ''), COALESCE(t.result_meta, ''), COALESCE(t.error, ''), t.tool_call_count, t.created_at, t.completed_at
	FROM investigation_turns t JOIN investigations i ON i.id = t.investigation_id
	WHERE t.investigation_id = ? AND i.user_id = ? ORDER BY t.turn_number`

const toolCallsQuery = `SELECT COALESCE(c.turn_id, 0), c.seq, c.tool_name, c.arguments, COALESCE(c.result, ''), c.result_bytes,
		c.result_truncated, c.summary, COALESCE(c.error, ''), c.counted, c.duration_ms, c.created_at
	FROM investigation_tool_calls c JOIN investigations i ON i.id = c.investigation_id
	WHERE c.investigation_id = ? AND i.user_id = ? ORDER BY c.seq`

// Turns returns the turns of an investigation owned by userID, in order.
func (s *SQLStore) Turns(ctx context.Context, userID, id int64) ([]Turn, error) {
	rows, err := s.db.QueryContext(ctx, turnsQuery, id, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Turn
	for rows.Next() {
		var (
			t         Turn
			meta      string
			created   string
			completed sql.NullString
		)
		if err := rows.Scan(&t.ID, &t.InvestigationID, &t.Number, &t.Question, &t.Status, &t.Result, &meta, &t.Error,
			&t.ToolCallCount, &created, &completed); err != nil {
			return nil, err
		}
		if meta != "" {
			_ = json.Unmarshal([]byte(meta), &t.Meta)
		}
		t.CreatedAt, _ = database.ParseTime(created)
		if completed.Valid {
			t.CompletedAt, _ = database.ParseTime(completed.String)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ToolCalls returns the trace of an investigation owned by userID, in order.
func (s *SQLStore) ToolCalls(ctx context.Context, userID, id int64) ([]ToolCall, error) {
	rows, err := s.db.QueryContext(ctx, toolCallsQuery, id, userID)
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
		if err := rows.Scan(&c.TurnID, &c.Seq, &c.ToolName, &c.Arguments, &c.Result, &c.ResultBytes, &c.ResultTruncated,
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

func nullableID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

// escapeLike escapes LIKE wildcards for a pattern used with ESCAPE '\'.
func escapeLike(q string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
