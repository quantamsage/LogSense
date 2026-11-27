package logstore

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxPatternRunes caps stored patterns; longer messages are grouped by prefix.
const maxPatternRunes = 300

var (
	uuidRe   = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	emailRe  = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	ipRe     = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
	hexRe    = regexp.MustCompile(`\b(?:0[xX])?[0-9a-fA-F]{8,}\b`)
	numberRe = regexp.MustCompile(`\d+(?:\.\d+)?`)
	spaceRe  = regexp.MustCompile(`\s+`)
)

// MessagePattern normalizes a log message for grouping: variable parts such as
// numbers, UUIDs, hex IDs, IP addresses and email addresses become
// placeholders, so "timeout after 3012ms" and "timeout after 2998ms" group
// together as "timeout after <n>ms". Specific shapes are replaced before plain
// numbers, so "10.0.0.7" becomes <ip> rather than <n>.<n>.<n>.<n>.
func MessagePattern(message string) string {
	p := strings.TrimSpace(message)
	p = uuidRe.ReplaceAllString(p, "<uuid>")
	p = emailRe.ReplaceAllString(p, "<email>")
	p = ipRe.ReplaceAllString(p, "<ip>")
	// Long hex tokens are IDs (hashes, trace IDs) only if they contain a digit;
	// a word such as "deadbeefcafe" without digits is kept.
	p = hexRe.ReplaceAllStringFunc(p, func(tok string) string {
		if strings.ContainsAny(tok, "0123456789") {
			return "<hex>"
		}
		return tok
	})
	p = numberRe.ReplaceAllString(p, "<n>")
	p = spaceRe.ReplaceAllString(p, " ")
	if utf8.RuneCountInString(p) > maxPatternRunes {
		p = string([]rune(p)[:maxPatternRunes]) + "…"
	}
	return p
}

// BackfillMessagePatterns fills message_pattern for rows stored before the
// column existed, in batches, and returns how many rows were updated.
func (s *Store) BackfillMessagePatterns(ctx context.Context) (int, error) {
	const batch = 1000
	total := 0
	for {
		n, err := s.backfillBatch(ctx, batch)
		total += n
		if err != nil || n < batch {
			return total, err
		}
	}
}

func (s *Store) backfillBatch(ctx context.Context, limit int) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck

	rows, err := tx.QueryContext(ctx, `SELECT id, message FROM logs WHERE message_pattern IS NULL LIMIT ?`, limit)
	if err != nil {
		return 0, err
	}
	type pending struct {
		id      int64
		pattern string
	}
	var todo []pending
	for rows.Next() {
		var (
			id  int64
			msg string
		)
		if err := rows.Scan(&id, &msg); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, pending{id, MessagePattern(msg)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(todo) == 0 {
		return 0, nil
	}
	stmt, err := tx.PrepareContext(ctx, `UPDATE logs SET message_pattern = ? WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for _, p := range todo {
		if _, err := stmt.ExecContext(ctx, p.pattern, p.id); err != nil {
			return 0, fmt.Errorf("backfill pattern: %w", err)
		}
	}
	return len(todo), tx.Commit()
}
