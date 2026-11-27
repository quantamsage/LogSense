package ingest

import (
	"testing"
	"time"
)

func TestNormalizeLevel(t *testing.T) {
	cases := map[string]string{
		"TRACE": LevelDebug, "debug": LevelDebug,
		"Info": LevelInfo, "notice": LevelInfo,
		"WARNING": LevelWarn, "warn": LevelWarn,
		"err": LevelError, "ERROR": LevelError, "severe": LevelError,
		"CRITICAL": LevelFatal, "crit": LevelFatal, "panic": LevelFatal, "emerg": LevelFatal, "fatal": LevelFatal,
		" error ": LevelError,
		"loud":    "", "": "", "E": "",
	}
	for in, want := range cases {
		if got := NormalizeLevel(in); got != want {
			t.Errorf("NormalizeLevel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeNumericLevel(t *testing.T) {
	cases := map[float64]string{
		0: LevelFatal, 2: LevelFatal, 3: LevelError, 4: LevelWarn, 6: LevelInfo, 7: LevelDebug,
		10: LevelDebug, 30: LevelInfo, 40: LevelWarn, 50: LevelError, 60: LevelFatal,
		8: "", 35: "", 3.5: "", -1: "",
	}
	for in, want := range cases {
		if got := NormalizeNumericLevel(in); got != want {
			t.Errorf("NormalizeNumericLevel(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestParseTimestamp(t *testing.T) {
	want := time.Date(2026, 11, 20, 9, 14, 3, 120_000_000, time.UTC)
	for _, in := range []string{
		"2026-11-20T09:14:03.120Z",
		"2026-11-20T12:14:03.120+03:00",
		"2026-11-20T09:14:03.120",
		"2026-11-20 09:14:03.120",
		"2026-11-20 09:14:03,120",
		"2026-11-20 12:14:03.120+0300",
		"2026/11/20 09:14:03.120",
		"1795166043.12",
		"1795166043120",
	} {
		got, ok := ParseTimestamp(in)
		if !ok || !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("ParseTimestamp(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}

	apache, ok := ParseTimestamp("20/Nov/2026:12:14:03 +0300")
	if !ok || !apache.Equal(want.Truncate(time.Second)) {
		t.Errorf("apache format: %v %v", apache, ok)
	}

	for _, bad := range []string{"", "yesterday", "2026-13-45", "12345", "99999999999999999999", "1.2.3", "-5"} {
		if got, ok := ParseTimestamp(bad); ok {
			t.Errorf("ParseTimestamp(%q) accepted as %v", bad, got)
		}
	}
}

func TestEpochTimestampUnits(t *testing.T) {
	want := time.Date(2026, 11, 20, 9, 14, 3, 0, time.UTC)
	for _, n := range []float64{1795166043, 1795166043e3, 1795166043e6, 1795166043e9} {
		if got, ok := EpochTimestamp(n); !ok || !got.Equal(want) {
			t.Errorf("EpochTimestamp(%v) = %v %v", n, got, ok)
		}
	}
	if _, ok := EpochTimestamp(0); ok {
		t.Error("zero epoch accepted")
	}
}

func TestSyslogTimestamp(t *testing.T) {
	ref := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	got, ok := SyslogTimestamp("Nov 20 09:14:03", ref)
	if !ok || !got.Equal(time.Date(2026, 11, 20, 9, 14, 3, 0, time.UTC)) {
		t.Fatalf("same year: %v %v", got, ok)
	}
	got, ok = SyslogTimestamp("Nov  2 09:14:03", ref)
	if !ok || got.Day() != 2 {
		t.Fatalf("space-padded day: %v %v", got, ok)
	}
	// A December entry read in January belongs to the previous year.
	got, ok = SyslogTimestamp("Dec 31 23:59:59", time.Date(2027, 1, 1, 0, 30, 0, 0, time.UTC))
	if !ok || got.Year() != 2026 {
		t.Fatalf("year rollover: %v %v", got, ok)
	}
	if _, ok := SyslogTimestamp("Foo 99 99:99:99", ref); ok {
		t.Fatal("garbage accepted")
	}
}
