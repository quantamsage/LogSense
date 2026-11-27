package ingest

import (
	"strings"
	"time"
	"unicode/utf8"
)

// Size limits applied to stored fields.
const (
	maxFieldLen   = 200       // service, component, source
	maxMessageLen = 64 * 1024 // message and raw_content
)

// Entry is one normalized log record.
type Entry struct {
	// LineNumber is the 1-based line in the file (for top-level JSON arrays,
	// the 1-based position of the element in the array).
	LineNumber int
	Timestamp  time.Time // zero when unknown
	Level      string    // one of the Level* constants, or "" when unknown
	Message    string
	Service    string
	Component  string
	Source     string
	// Raw is the original record text, kept verbatim (after UTF-8 repair).
	Raw string
	// Structured is false when no known format matched and the line was
	// stored as-is with Message = Raw.
	Structured bool
}

// clean makes a value safe to store: valid UTF-8, trimmed, length-capped.
func clean(s string, limit int) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, "�"))
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func (e *Entry) finish() {
	e.Message = clean(e.Message, maxMessageLen)
	e.Raw = clean(e.Raw, maxMessageLen)
	e.Service = clean(e.Service, maxFieldLen)
	e.Component = clean(e.Component, maxFieldLen)
	e.Source = clean(e.Source, maxFieldLen)
	if e.Message == "" {
		e.Message = e.Raw
	}
}
