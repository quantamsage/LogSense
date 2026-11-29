-- Conversational investigations: every question in an investigation is a
-- turn with its own status, analysis and tool calls. The investigations row
-- keeps the first question and mirrors the state of the latest turn.

CREATE TABLE investigation_turns (
    id               INTEGER PRIMARY KEY,
    investigation_id INTEGER NOT NULL REFERENCES investigations (id) ON DELETE CASCADE,
    -- Position in the thread, from 1 (the original question).
    turn_number      INTEGER NOT NULL CHECK (turn_number >= 1),
    question         TEXT    NOT NULL CHECK (length(question) BETWEEN 1 AND 2000),
    status           TEXT    NOT NULL DEFAULT 'running'
                             CHECK (status IN ('running', 'completed', 'incomplete', 'failed')),
    result           TEXT,
    result_meta      TEXT    CHECK (result_meta IS NULL OR json_valid(result_meta)),
    error            TEXT,
    -- Tool executions of this turn counted against the per-turn maximum.
    tool_call_count  INTEGER NOT NULL DEFAULT 0 CHECK (tool_call_count >= 0),
    created_at       TEXT    NOT NULL,
    completed_at     TEXT,
    CHECK ((status = 'running') = (completed_at IS NULL)),
    UNIQUE (investigation_id, turn_number)
);

-- Each tool call belongs to the turn that made it. NULL only for rows written
-- by code that predates turns, and those are backfilled below.
ALTER TABLE investigation_tool_calls ADD COLUMN turn_id INTEGER REFERENCES investigation_turns (id) ON DELETE CASCADE;

-- Existing investigations become single-turn threads.
INSERT INTO investigation_turns
    (investigation_id, turn_number, question, status, result, result_meta, error, tool_call_count, created_at, completed_at)
SELECT id, 1, question, status, result, result_meta, error, tool_call_count, created_at, completed_at
FROM investigations;

UPDATE investigation_tool_calls
SET turn_id = (SELECT t.id FROM investigation_turns t
               WHERE t.investigation_id = investigation_tool_calls.investigation_id AND t.turn_number = 1);

CREATE INDEX idx_investigation_tool_calls_turn ON investigation_tool_calls (turn_id);
