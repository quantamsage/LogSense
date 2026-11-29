package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"logsense/internal/investigation"
)

// step is one tool call in the progress list.
type step struct {
	Seq   int    `json:"seq"`
	Tool  string `json:"tool"`
	Label string `json:"label"`
	// State is "ok", "error" or "skipped" (not run: over the limit).
	State string `json:"state"`
}

func stepOf(c investigation.ToolCall) step {
	st := "ok"
	switch {
	case !c.Counted && c.Error != "":
		st = "skipped"
	case c.Error != "":
		st = "error"
	}
	return step{Seq: c.Seq, Tool: c.ToolName, Label: investigation.DescribeStep(c), State: st}
}

// callsByTurn groups tool calls by turn ID. Calls stored without a turn
// (before turns existed) belong to the first turn.
func callsByTurn(turns []investigation.Turn, calls []investigation.ToolCall) map[int64][]investigation.ToolCall {
	out := map[int64][]investigation.ToolCall{}
	var first int64
	if len(turns) > 0 {
		first = turns[0].ID
	}
	for _, c := range calls {
		id := c.TurnID
		if id == 0 {
			id = first
		}
		out[id] = append(out[id], c)
	}
	return out
}

type turnStatus struct {
	Number        int                  `json:"number"`
	Question      string               `json:"question"`
	Status        investigation.Status `json:"status"`
	ToolCallCount int                  `json:"tool_call_count"`
	Steps         []step               `json:"steps"`
}

type statusResponse struct {
	ID            int64                `json:"id"`
	Status        investigation.Status `json:"status"`
	Running       bool                 `json:"running"`
	ToolCallCount int                  `json:"tool_call_count"`
	Turns         []turnStatus         `json:"turns"`
}

// handleInvestigationStatus returns the progress of an investigation as JSON
// for the workspace's poller. Only the owner can read it; anyone else gets
// the same 404 as for a missing investigation.
func (s *Server) handleInvestigationStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.investigations == nil {
		writeJSONError(w, http.StatusNotFound)
		return
	}
	ctx := r.Context()
	userID := userFrom(ctx).ID
	inv, err := s.investigations.Get(ctx, userID, id)
	if errors.Is(err, investigation.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound)
		return
	}
	var turns []investigation.Turn
	var calls []investigation.ToolCall
	if err == nil {
		turns, err = s.investigations.Turns(ctx, userID, id)
	}
	if err == nil {
		calls, err = s.investigations.ToolCalls(ctx, userID, id)
	}
	if err != nil {
		s.logger.Error("investigation status", "err", err)
		writeJSONError(w, http.StatusInternalServerError)
		return
	}
	resp := statusResponse{ID: inv.ID, Status: inv.Status, Running: inv.Status == investigation.StatusRunning,
		ToolCallCount: inv.ToolCallCount, Turns: []turnStatus{}}
	byTurn := callsByTurn(turns, calls)
	for _, t := range turns {
		ts := turnStatus{Number: t.Number, Question: t.Question, Status: t.Status, ToolCallCount: t.ToolCallCount, Steps: []step{}}
		for _, c := range byTurn[t.ID] {
			ts.Steps = append(ts.Steps, stepOf(c))
		}
		resp.Turns = append(resp.Turns, ts)
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v) // escapes <, > and & inside strings
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(b) //nolint:errcheck
}

func writeJSONError(w http.ResponseWriter, status int) {
	writeJSON(w, status, map[string]string{"error": http.StatusText(status)})
}
