// Package investigation runs AI investigations: a bounded loop in which the
// model requests tools, the server validates and executes them for the
// authenticated user only, and the model finally writes an evidence-based
// analysis whose cited log IDs are verified. The engine depends only on small
// interfaces (provider, tools, trace recorder), not on HTTP or SQL.
package investigation

// Outcome is the final state of an investigation.
type Outcome struct {
	Status Status
	Result string // the model's final analysis, possibly partial
	Meta   ResultMeta
	Error  string // why it failed or is incomplete; safe to show
}

// CitationStatus says whether a log ID cited in the analysis is backed by
// evidence the model actually retrieved.
type CitationStatus string

const (
	// CitationVerified: returned by a tool during this investigation (and
	// therefore owned by the user).
	CitationVerified CitationStatus = "verified"
	// CitationNotRetrieved: the user owns the entry, but no tool returned it
	// in this investigation, so the model cannot have seen it.
	CitationNotRetrieved CitationStatus = "not_retrieved"
	// CitationUnknown: no such entry for this user. Possibly invented.
	CitationUnknown CitationStatus = "unknown"
)

// Citation is one log ID referenced by the analysis.
type Citation struct {
	LogID  int64          `json:"log_id"`
	Status CitationStatus `json:"status"`
}

// ResultMeta holds the server's checks of the analysis and loop statistics.
type ResultMeta struct {
	Citations       []Citation `json:"citations,omitempty"`
	MissingSections []string   `json:"missing_sections,omitempty"`
	Warnings        []string   `json:"warnings,omitempty"`
	// Confidence is the level stated in the analysis: high, medium or low.
	Confidence string `json:"confidence,omitempty"`
	// EvidenceLevels counts the evidence-level labels used in the analysis,
	// keyed by LevelConfirmed, LevelStrong, LevelPossible, LevelInsufficient.
	EvidenceLevels map[string]int `json:"evidence_levels,omitempty"`
	// Claims are statements the server could not match to the retrieved
	// evidence (unknown services, unsupported counts, ...).
	Claims []Claim `json:"claims,omitempty"`
	// StopReason explains how the loop ended (e.g. "final_answer",
	// "tool_limit_forced_answer", "max_tokens").
	StopReason   string `json:"stop_reason,omitempty"`
	ModelCalls   int    `json:"model_calls"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
}

// Verified returns the cited IDs that are backed by retrieved evidence.
func (m ResultMeta) Verified() map[int64]bool {
	out := map[int64]bool{}
	for _, c := range m.Citations {
		if c.Status == CitationVerified {
			out[c.LogID] = true
		}
	}
	return out
}

// Flagged returns citations that are not backed by retrieved evidence.
func (m ResultMeta) Flagged() []Citation {
	var out []Citation
	for _, c := range m.Citations {
		if c.Status != CitationVerified {
			out = append(out, c)
		}
	}
	return out
}

// VerifiedIDs returns the verified cited IDs in citation order.
func (m ResultMeta) VerifiedIDs() []int64 {
	var out []int64
	for _, c := range m.Citations {
		if c.Status == CitationVerified {
			out = append(out, c.LogID)
		}
	}
	return out
}
