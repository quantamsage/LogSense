-- AI investigations and the trace of every tool call they made.

CREATE TABLE investigations (
    id              INTEGER PRIMARY KEY,
    user_id         INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    question        TEXT    NOT NULL CHECK (length(question) BETWEEN 1 AND 2000),
    -- running → completed (final answer), incomplete (stopped by a bound or a
    -- truncated answer, partial result kept) or failed (provider error,
    -- timeout, restart).
    status          TEXT    NOT NULL DEFAULT 'running'
                            CHECK (status IN ('running', 'completed', 'incomplete', 'failed')),
    -- Final analysis as written by the model (plain text with section headings).
    result          TEXT,
    -- Server-side checks of the result: citation verification and warnings.
    result_meta     TEXT    CHECK (result_meta IS NULL OR json_valid(result_meta)),
    -- Provider and model ID, e.g. "anthropic/claude-opus-5-5".
    model           TEXT    NOT NULL CHECK (length(model) BETWEEN 1 AND 200),
    error           TEXT,
    -- Tool executions counted against the configured maximum.
    tool_call_count INTEGER NOT NULL DEFAULT 0 CHECK (tool_call_count >= 0),
    created_at      TEXT    NOT NULL,
    completed_at    TEXT,
    CHECK ((status = 'running') = (completed_at IS NULL))
);

CREATE INDEX idx_investigations_user_created ON investigations (user_id, created_at);
CREATE INDEX idx_investigations_status       ON investigations (status);

CREATE TABLE investigation_tool_calls (
    id               INTEGER PRIMARY KEY,
    investigation_id INTEGER NOT NULL REFERENCES investigations (id) ON DELETE CASCADE,
    -- Order of the call within its investigation, from 1.
    seq              INTEGER NOT NULL CHECK (seq >= 1),
    tool_name        TEXT    NOT NULL CHECK (length(tool_name) BETWEEN 1 AND 100),
    -- Arguments as the model sent them (always valid JSON: unparseable input
    -- is stored as {"invalid_json": "<excerpt>"}).
    arguments        TEXT    NOT NULL CHECK (json_valid(arguments)),
    -- JSON result returned to the model; NULL when the call failed. Results
    -- over the storage cap are replaced by {"truncated": true, ...}.
    result           TEXT    CHECK (result IS NULL OR json_valid(result)),
    result_bytes     INTEGER NOT NULL DEFAULT 0 CHECK (result_bytes >= 0),
    result_truncated INTEGER NOT NULL DEFAULT 0 CHECK (result_truncated IN (0, 1)),
    summary          TEXT    NOT NULL DEFAULT '',
    -- Error code and message returned to the model (is_error), if any.
    error            TEXT,
    -- 0 when the call was refused without running (e.g. over the limit).
    counted          INTEGER NOT NULL DEFAULT 1 CHECK (counted IN (0, 1)),
    duration_ms      INTEGER NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    created_at       TEXT    NOT NULL,
    UNIQUE (investigation_id, seq)
);
