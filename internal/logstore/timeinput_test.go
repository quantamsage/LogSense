package logstore

import (
	"errors"
	"testing"
	"time"
)

func TestParseTimeInput(t *testing.T) {
	want := time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)
	for _, in := range []string{
		"2026-11-20T09:30", "2026-11-20T09:30:00", "2026-11-20 09:30", "  2026-11-20T09:30:00Z ",
		"2026-11-20T12:30:00+03:00", "2026-11-20T09:30:00.000",
	} {
		got, err := ParseTimeInput(in)
		if err != nil || !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("ParseTimeInput(%q) = %v, %v", in, got, err)
		}
	}
	if got, err := ParseTimeInput("2026-11-20"); err != nil || !got.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("date only: %v %v", got, err)
	}
	if got, err := ParseTimeInput(""); err != nil || !got.IsZero() {
		t.Errorf("empty: %v %v", got, err)
	}
	for _, bad := range []string{"yesterday", "2026-13-01", "2026-11-20T25:00", "1' OR '1'='1", "0001-01-01T00:00",
		"2026-11-20T09:30:00Z and some more text to make it long"} {
		if _, err := ParseTimeInput(bad); !errors.Is(err, ErrInvalidFilter) {
			t.Errorf("ParseTimeInput(%q) accepted", bad)
		}
	}
}

func TestFormatTimeInput(t *testing.T) {
	if got := FormatTimeInput(time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)); got != "2026-11-20T09:30" {
		t.Errorf("got %q", got)
	}
	if got := FormatTimeInput(time.Date(2026, 11, 20, 9, 30, 15, 0, time.FixedZone("x", 3600))); got != "2026-11-20T08:30:15" {
		t.Errorf("got %q", got)
	}
	if FormatTimeInput(time.Time{}) != "" {
		t.Error("zero time not empty")
	}
}
