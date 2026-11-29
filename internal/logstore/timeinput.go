package logstore

import (
	"fmt"
	"strings"
	"time"
)

// Accepted time formats for filters, most specific first. Inputs without a
// zone (including the browser's datetime-local value) are taken as UTC, the
// zone every stored timestamp uses.
var timeInputLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
	"2006-01-02",
}

// ParseTimeInput parses a user-supplied time. An empty string returns the
// zero time and no error.
func ParseTimeInput(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if len(s) > 40 {
		return time.Time{}, fmt.Errorf("%w: time %q is too long", ErrInvalidFilter, s[:40]+"…")
	}
	for _, layout := range timeInputLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			if t.Year() < 1970 || t.Year() > 9999 {
				break
			}
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: %q is not a valid time (use YYYY-MM-DD HH:MM, in UTC)", ErrInvalidFilter, s)
}

// FormatTimeInput renders t for a datetime-local input (UTC, seconds kept
// only when non-zero).
func FormatTimeInput(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	t = t.UTC()
	if t.Second() == 0 && t.Nanosecond() == 0 {
		return t.Format("2006-01-02T15:04")
	}
	return t.Format("2006-01-02T15:04:05")
}
