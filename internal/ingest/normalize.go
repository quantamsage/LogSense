// Package ingest turns raw log files into normalized log entries.
//
// Parsing is pure (no database access) so every format can be tested in
// isolation; the Ingester in ingester.go streams a file through the parsers
// and hands batches of entries to a store.
package ingest

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// Normalized severity levels.
const (
	LevelDebug = "DEBUG"
	LevelInfo  = "INFO"
	LevelWarn  = "WARN"
	LevelError = "ERROR"
	LevelFatal = "FATAL"
)

var levelAliases = map[string]string{
	"trace": LevelDebug, "debug": LevelDebug, "dbg": LevelDebug, "verbose": LevelDebug, "fine": LevelDebug,
	"finer": LevelDebug, "finest": LevelDebug,
	"info": LevelInfo, "information": LevelInfo, "informational": LevelInfo, "inf": LevelInfo,
	"notice": LevelInfo, "ok": LevelInfo,
	"warn": LevelWarn, "warning": LevelWarn, "wrn": LevelWarn,
	"error": LevelError, "err": LevelError, "eror": LevelError, "severe": LevelError, "failure": LevelError,
	"fatal": LevelFatal, "critical": LevelFatal, "crit": LevelFatal, "panic": LevelFatal,
	"emerg": LevelFatal, "emergency": LevelFatal, "alert": LevelFatal,
}

// NormalizeLevel maps a level name (any case) to one of the five normalized
// levels. Unknown names return "" so the level is stored as NULL rather than
// guessed; the original text is always kept in the raw record.
func NormalizeLevel(raw string) string {
	return levelAliases[strings.ToLower(strings.TrimSpace(raw))]
}

// NormalizeNumericLevel maps numeric levels. Values 0–7 are syslog severities;
// 10–60 follow the pino/bunyan convention (10 trace … 60 fatal).
func NormalizeNumericLevel(n float64) string {
	if n != math.Trunc(n) {
		return ""
	}
	switch v := int(n); {
	case v >= 0 && v <= 2:
		return LevelFatal // emerg, alert, crit
	case v == 3:
		return LevelError
	case v == 4:
		return LevelWarn
	case v == 5 || v == 6:
		return LevelInfo
	case v == 7:
		return LevelDebug
	case v == 10 || v == 20:
		return LevelDebug
	case v == 30:
		return LevelInfo
	case v == 40:
		return LevelWarn
	case v == 50:
		return LevelError
	case v == 60:
		return LevelFatal
	}
	return ""
}

// Timestamps outside this range are treated as unparseable (typos, counters
// mistaken for epochs, ...).
var (
	minTime = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	maxTime = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
)

// Layouts tried for string timestamps, most specific first. Layouts without
// a zone are interpreted as UTC.
var timestampLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999Z0700",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999Z0700",
	"2006-01-02 15:04:05.999999999 -0700",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05,999999999", // log4j / Python logging
	"2006-01-02T15:04:05,999999999",
	"2006/01/02 15:04:05.999999999", // Go log package
	"2006/01/02 15:04:05",
	"02/Jan/2006:15:04:05 -0700", // Apache / nginx
	time.RFC1123Z,
	time.RFC1123,
	time.ANSIC,
	time.UnixDate,
	"2006-01-02",
}

// ParseTimestamp parses a timestamp string and returns it in UTC.
func ParseTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 64 {
		return time.Time{}, false
	}
	if isDigits(s) {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return time.Time{}, false
		}
		return EpochTimestamp(n)
	}
	for _, layout := range timestampLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return inRange(t)
		}
	}
	return time.Time{}, false
}

// EpochTimestamp interprets a number as Unix time in seconds, milliseconds,
// microseconds or nanoseconds, chosen by magnitude. Numbers below 1e9
// (September 2001 in seconds) are rejected: they are far more likely to be
// counters or IDs than timestamps.
func EpochTimestamp(n float64) (time.Time, bool) {
	if n < 1e9 || math.IsNaN(n) || math.IsInf(n, 0) {
		return time.Time{}, false
	}
	var t time.Time
	switch {
	case n < 1e11: // seconds (until year 5138)
		sec, frac := math.Modf(n)
		// Round to microseconds to undo float noise such as .12 -> .119999885.
		t = time.Unix(int64(sec), int64(math.Round(frac*1e6))*1000)
	case n < 1e14: // milliseconds
		t = time.UnixMilli(int64(n))
	case n < 1e17: // microseconds
		t = time.UnixMicro(int64(n))
	default: // nanoseconds
		t = time.Unix(0, int64(n))
	}
	return inRange(t)
}

// SyslogTimestamp parses "Jan  2 15:04:05", which has no year or zone. The year
// is taken from ref (the upload time); a date that would lie more than a day in
// ref's future is assumed to be from the previous year. The result is UTC.
func SyslogTimestamp(raw string, ref time.Time) (time.Time, bool) {
	t, err := time.Parse("Jan _2 15:04:05", strings.Join(strings.Fields(raw), " "))
	if err != nil {
		if t, err = time.Parse("Jan 2 15:04:05", strings.Join(strings.Fields(raw), " ")); err != nil {
			return time.Time{}, false
		}
	}
	ref = ref.UTC()
	t = time.Date(ref.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	if t.After(ref.Add(24 * time.Hour)) {
		t = t.AddDate(-1, 0, 0)
	}
	return inRange(t)
}

func inRange(t time.Time) (time.Time, bool) {
	t = t.UTC()
	if t.Before(minTime) || !t.Before(maxTime) {
		return time.Time{}, false
	}
	return t, true
}

func isDigits(s string) bool {
	dot := false
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r == '.' && !dot && i > 0:
			dot = true
		default:
			return false
		}
	}
	return true
}
