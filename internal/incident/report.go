// Package incident turns a completed investigation into a structured
// incident report. The model writes the report with structured output from
// the investigation's own analyses and the evidence its tools retrieved; it
// gets no tools and no new data access. The server then validates every
// grounded field (log IDs, services, time period, evidence level) before the
// report is stored.
package incident

import (
	"encoding/json"
	"time"
)

// Evidence levels for the root cause, matching the investigation labels.
const (
	LevelConfirmed     = "confirmed"
	LevelStrong        = "strongly_supported"
	LevelPossible      = "possible"
	LevelInsufficient  = "insufficiently_supported"
	PriorityImmediate  = "immediate"
	PriorityShortTerm  = "short_term"
	PriorityLongTerm   = "long_term"
	ConfidenceHigh     = "high"
	ConfidenceMedium   = "medium"
	ConfidenceLow      = "low"
	timeLayoutReported = time.RFC3339
)

// Report is the structured incident report. Its JSON form is what the model
// produces (see Schema) and what is stored in incident_reports.report_content.
type Report struct {
	Title            string            `json:"title"`
	ExecutiveSummary string            `json:"executive_summary"`
	AffectedServices []AffectedService `json:"affected_services"`
	TimePeriod       TimePeriod        `json:"time_period"`
	LogEvidence      []LogEvidence     `json:"log_evidence"`
	ErrorPatterns    []ErrorPattern    `json:"error_patterns"`
	RootCause        RootCause         `json:"root_cause"`
	Impact           Impact            `json:"impact"`
	Remediation      []Remediation     `json:"remediation"`
	Confidence       string            `json:"confidence"`
}

// AffectedService is a service involved in the incident.
type AffectedService struct {
	Name   string `json:"name"`
	Impact string `json:"impact"`
}

// TimePeriod is when the incident happened, in UTC (RFC 3339).
type TimePeriod struct {
	Start       string `json:"start"`
	End         string `json:"end"`
	Description string `json:"description"`
}

// LogEvidence is one log entry that supports the report.
type LogEvidence struct {
	LogID       int64  `json:"log_id"`
	Description string `json:"description"`
}

// ErrorPattern is a recurring error seen during the incident.
type ErrorPattern struct {
	Pattern     string   `json:"pattern"`
	Services    []string `json:"services"`
	Description string   `json:"description"`
}

// RootCause is the most likely cause and how well the evidence supports it.
type RootCause struct {
	Summary        string  `json:"summary"`
	EvidenceLevel  string  `json:"evidence_level"`
	EvidenceLogIDs []int64 `json:"evidence_log_ids"`
	Reasoning      string  `json:"reasoning"`
}

// Impact describes the operational and business consequences.
type Impact struct {
	Operational string `json:"operational"`
	Business    string `json:"business"`
}

// Remediation is one recommended step.
type Remediation struct {
	Step     string `json:"step"`
	Priority string `json:"priority"`
}

// Start and End parse the time period (zero when empty or invalid).
func (p TimePeriod) StartTime() time.Time { return parseReportTime(p.Start) }
func (p TimePeriod) EndTime() time.Time   { return parseReportTime(p.End) }

func parseReportTime(s string) time.Time {
	t, err := time.Parse(timeLayoutReported, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// LevelName is the display name of an evidence level.
func LevelName(level string) string {
	switch level {
	case LevelConfirmed:
		return "Confirmed"
	case LevelStrong:
		return "Strongly supported"
	case LevelPossible:
		return "Possible"
	case LevelInsufficient:
		return "Insufficiently supported"
	}
	return level
}

// PriorityName is the display name of a remediation priority.
func PriorityName(p string) string {
	switch p {
	case PriorityImmediate:
		return "Immediate"
	case PriorityShortTerm:
		return "Short term"
	case PriorityLongTerm:
		return "Long term"
	}
	return p
}

// Schema is the JSON Schema the model's output must follow (structured
// output). It uses only the subset structured outputs support: every object
// closes with additionalProperties false and lists all its fields as
// required; length and count limits are enforced by Validate instead.
var Schema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["title", "executive_summary", "affected_services", "time_period", "log_evidence", "error_patterns", "root_cause", "impact", "remediation", "confidence"],
  "properties": {
    "title": {"type": "string", "description": "Short incident title, under 120 characters."},
    "executive_summary": {"type": "string", "description": "Three to five sentences for a non-specialist: what failed, when, the impact and the most likely cause with its evidence level."},
    "affected_services": {
      "type": "array",
      "description": "Services affected, using service names exactly as they appear in the evidence.",
      "items": {
        "type": "object", "additionalProperties": false, "required": ["name", "impact"],
        "properties": {
          "name": {"type": "string"},
          "impact": {"type": "string", "description": "One sentence: how this service was affected."}
        }
      }
    },
    "time_period": {
      "type": "object", "additionalProperties": false, "required": ["start", "end", "description"],
      "properties": {
        "start": {"type": "string", "format": "date-time", "description": "UTC start of the incident, taken from evidence timestamps."},
        "end": {"type": "string", "format": "date-time", "description": "UTC end of the incident (or of the evidence, if it was ongoing)."},
        "description": {"type": "string"}
      }
    },
    "log_evidence": {
      "type": "array",
      "description": "The most relevant evidence entries (at most 20), each by its log id with a one-line description.",
      "items": {
        "type": "object", "additionalProperties": false, "required": ["log_id", "description"],
        "properties": {
          "log_id": {"type": "integer"},
          "description": {"type": "string"}
        }
      }
    },
    "error_patterns": {
      "type": "array",
      "items": {
        "type": "object", "additionalProperties": false, "required": ["pattern", "services", "description"],
        "properties": {
          "pattern": {"type": "string", "description": "The recurring error message or its normalized form."},
          "services": {"type": "array", "items": {"type": "string"}},
          "description": {"type": "string", "description": "How often and when it occurred, only as far as the evidence shows."}
        }
      }
    },
    "root_cause": {
      "type": "object", "additionalProperties": false, "required": ["summary", "evidence_level", "evidence_log_ids", "reasoning"],
      "properties": {
        "summary": {"type": "string"},
        "evidence_level": {"type": "string", "enum": ["confirmed", "strongly_supported", "possible", "insufficiently_supported"]},
        "evidence_log_ids": {"type": "array", "items": {"type": "integer"}},
        "reasoning": {"type": "string", "description": "The chain of events, separating what the logs show from what is inferred."}
      }
    },
    "impact": {
      "type": "object", "additionalProperties": false, "required": ["operational", "business"],
      "properties": {
        "operational": {"type": "string"},
        "business": {"type": "string", "description": "Likely business impact; say when the logs cannot show it."}
      }
    },
    "remediation": {
      "type": "array",
      "items": {
        "type": "object", "additionalProperties": false, "required": ["step", "priority"],
        "properties": {
          "step": {"type": "string"},
          "priority": {"type": "string", "enum": ["immediate", "short_term", "long_term"]}
        }
      }
    },
    "confidence": {"type": "string", "enum": ["high", "medium", "low"]}
  }
}`)
