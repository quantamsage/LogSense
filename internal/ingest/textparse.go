package ingest

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Plain-text formats, tried in order by ParseTextLine:
//
//  1. a JSON object on one line (JSON-lines inside a .log file)
//  2. Apache/nginx common or combined access log
//  3. syslog RFC 5424:  <34>1 2026-11-20T09:14:03Z host app 123 ID47 - message
//  4. syslog RFC 3164:  <34>Nov 20 09:14:03 host app[123]: message
//  5. application log:  2026-11-20 09:14:03.120 ERROR [service/component] message
//     (level may be bracketed; the [service] part and the level are optional)
//  6. logfmt:           time=... level=warn msg="..." service=auth
//  7. level prefix:     ERROR: message | [WARN] message | ERROR:logger:message
//
// Anything else is stored unchanged as an unstructured record.

var (
	accessRe = regexp.MustCompile(
		`^(\S+) \S+ (\S+) \[([^\]]+)\] "([^"]*)" (\d{3}) (\S+)(?: "([^"]*)" "([^"]*)")?`)
	syslog5424Re = regexp.MustCompile(
		`^<(\d{1,3})>1 (\S+) (\S+) (\S+) (\S+) (\S+) (-|(?:\[[^\]]*\])+) ?(.*)$`)
	syslog3164Re = regexp.MustCompile(
		`^(?:<(\d{1,3})>)?([A-Z][a-z]{2} +\d{1,2} \d{2}:\d{2}:\d{2}) (\S+) ([^\s:\[]+)(?:\[(\d+)\])?: ?(.*)$`)
	appRe = regexp.MustCompile(
		`^(\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?(?: ?(?:Z|[+-]\d{2}:?\d{2}))?)` + // timestamp
			`\s+(?:\[([A-Za-z]{2,12})\]|([A-Za-z]{2,12})\b)?` + // optional level
			`\s*(?:\[([^\]\s]{1,100})\])?` + // optional [service] or [service/component]
			`\s*(?:- )?(.*)$`)
	levelPrefixRe = regexp.MustCompile(`^\[?([A-Za-z]{3,9})\]?(?::|\s+-?\s*)(.*)$`)
	pythonRe      = regexp.MustCompile(`^([A-Z]{4,8}):([\w.\-]+):(.*)$`)
	leadingLevel  = regexp.MustCompile(`(?i)^(error|warn(?:ing)?|info|debug|fatal|critical|crit|panic)\b[:\s]`)
)

// ParseTextLine parses one line of a plain-text log. It never fails: lines in
// no known format come back with Structured=false and Message=Raw. ref is used
// to give syslog timestamps (which have no year) a year.
func ParseTextLine(line string, lineNumber int, ref time.Time) Entry {
	e, ok := parseStructuredLine(line, lineNumber, ref)
	if !ok {
		e = Entry{LineNumber: lineNumber, Raw: line, Message: line}
	}
	e.Raw = line
	e.finish()
	return e
}

func parseStructuredLine(line string, n int, ref time.Time) (Entry, bool) {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "{") {
		if e, err := ParseJSONRecord([]byte(trimmed), n); err == nil {
			return e, true
		}
	}
	for _, parse := range []func(string, int, time.Time) (Entry, bool){
		parseAccess, parseSyslog5424, parseSyslog3164, parseApp, parseLogfmt, parseLevelPrefix,
	} {
		if e, ok := parse(line, n, ref); ok {
			e.Structured = true
			return e, true
		}
	}
	return Entry{}, false
}

func parseAccess(line string, n int, _ time.Time) (Entry, bool) {
	m := accessRe.FindStringSubmatch(line)
	if m == nil {
		return Entry{}, false
	}
	ts, ok := ParseTimestamp(m[3])
	if !ok {
		return Entry{}, false
	}
	status, _ := strconv.Atoi(m[5])
	level := LevelInfo
	switch {
	case status >= 500:
		level = LevelError
	case status >= 400:
		level = LevelWarn
	}
	return Entry{
		LineNumber: n, Timestamp: ts, Level: level,
		Message:   strings.TrimSpace(m[4] + " " + m[5]),
		Component: "access-log", Source: m[1],
	}, true
}

func parseSyslog5424(line string, n int, _ time.Time) (Entry, bool) {
	m := syslog5424Re.FindStringSubmatch(line)
	if m == nil {
		return Entry{}, false
	}
	e := Entry{LineNumber: n, Level: syslogLevel(m[1]), Message: m[8]}
	if m[2] != "-" {
		e.Timestamp, _ = ParseTimestamp(m[2])
	}
	e.Source = nilDash(m[3])
	e.Service = nilDash(m[4])
	e.Component = nilDash(m[6]) // MSGID
	return e, true
}

func parseSyslog3164(line string, n int, ref time.Time) (Entry, bool) {
	m := syslog3164Re.FindStringSubmatch(line)
	if m == nil {
		return Entry{}, false
	}
	ts, ok := SyslogTimestamp(m[2], ref)
	if !ok {
		return Entry{}, false
	}
	e := Entry{LineNumber: n, Timestamp: ts, Source: m[3], Service: m[4], Message: m[6]}
	if m[1] != "" {
		e.Level = syslogLevel(m[1])
	} else if lm := leadingLevel.FindStringSubmatch(e.Message); lm != nil {
		e.Level = NormalizeLevel(lm[1])
	}
	return e, true
}

func parseApp(line string, n int, _ time.Time) (Entry, bool) {
	m := appRe.FindStringSubmatch(line)
	if m == nil {
		return Entry{}, false
	}
	ts, ok := ParseTimestamp(strings.Replace(m[1], " Z", "Z", 1))
	if !ok {
		return Entry{}, false
	}
	e := Entry{LineNumber: n, Timestamp: ts}
	rest := m[5]
	levelWord := m[2] + m[3]
	if levelWord != "" {
		if e.Level = NormalizeLevel(levelWord); e.Level == "" {
			// The word after the timestamp was not a level: it is part of the message.
			rest = strings.TrimSpace(line[len(m[1]):])
			e.Message = rest
			return e, true
		}
	}
	if m[4] != "" {
		e.Service, e.Component = splitServiceComponent(m[4])
	}
	e.Message = rest
	return e, true
}

func parseLogfmt(line string, n int, _ time.Time) (Entry, bool) {
	pairs, ok := splitLogfmt(line)
	if !ok || len(pairs) < 2 {
		return Entry{}, false
	}
	known := false
	obj := make(map[string]any, len(pairs))
	for k, v := range pairs {
		obj[k] = v
		lk := strings.ToLower(k)
		for _, group := range [][]string{timestampKeys, levelKeys, messageKeys} {
			for _, alias := range group {
				if lk == alias {
					known = true
				}
			}
		}
	}
	if !known {
		return Entry{}, false
	}
	e := entryFromObject(obj, line, n)
	if e.Level == "" {
		if v, ok := lookupString(obj, levelKeys); ok && isDigits(v) {
			f, _ := strconv.ParseFloat(v, 64)
			e.Level = NormalizeNumericLevel(f)
		}
	}
	return e, true
}

func parseLevelPrefix(line string, n int, _ time.Time) (Entry, bool) {
	if m := pythonRe.FindStringSubmatch(line); m != nil {
		if level := NormalizeLevel(m[1]); level != "" {
			return Entry{LineNumber: n, Level: level, Component: m[2], Message: m[3]}, true
		}
	}
	m := levelPrefixRe.FindStringSubmatch(line)
	if m == nil {
		return Entry{}, false
	}
	level := NormalizeLevel(m[1])
	// Require an all-caps or bracketed level so ordinary sentences ("Error
	// connecting...") are not misread as level prefixes.
	if level == "" || (m[1] != strings.ToUpper(m[1]) && !strings.HasPrefix(line, "[")) {
		return Entry{}, false
	}
	return Entry{LineNumber: n, Level: level, Message: m[2]}, true
}

// splitLogfmt splits key=value pairs; values may be double-quoted with
// backslash escapes. Any token without "=" means the line is not logfmt.
func splitLogfmt(line string) (map[string]string, bool) {
	pairs := map[string]string{}
	i := 0
	for i < len(line) {
		for i < len(line) && line[i] == ' ' {
			i++
		}
		if i >= len(line) {
			break
		}
		start := i
		for i < len(line) && line[i] != '=' && line[i] != ' ' && line[i] != '"' {
			i++
		}
		if i >= len(line) || line[i] != '=' || i == start {
			return nil, false
		}
		key := line[start:i]
		i++ // skip '='
		var value strings.Builder
		if i < len(line) && line[i] == '"' {
			i++
			closed := false
			for i < len(line) {
				c := line[i]
				if c == '\\' && i+1 < len(line) {
					value.WriteByte(line[i+1])
					i += 2
					continue
				}
				if c == '"' {
					closed = true
					i++
					break
				}
				value.WriteByte(c)
				i++
			}
			if !closed {
				return nil, false
			}
		} else {
			for i < len(line) && line[i] != ' ' {
				value.WriteByte(line[i])
				i++
			}
		}
		pairs[key] = value.String()
	}
	return pairs, true
}

// IsContinuation reports whether a line continues the previous record, such
// as an indented stack-trace frame or a Java "Caused by:" line.
func IsContinuation(line string) bool {
	if line == "" {
		return false
	}
	if line[0] == ' ' || line[0] == '\t' {
		return strings.TrimSpace(line) != ""
	}
	return strings.HasPrefix(line, "Caused by: ")
}

func syslogLevel(pri string) string {
	p, err := strconv.Atoi(pri)
	if err != nil || p > 191 {
		return ""
	}
	return NormalizeNumericLevel(float64(p % 8))
}

func splitServiceComponent(s string) (string, string) {
	if svc, comp, ok := strings.Cut(s, "/"); ok {
		return svc, comp
	}
	if svc, comp, ok := strings.Cut(s, ":"); ok {
		return svc, comp
	}
	return s, ""
}

func nilDash(s string) string {
	if s == "-" {
		return ""
	}
	return s
}
