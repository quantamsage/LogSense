-- Log uploads, normalized log entries and per-record parse failures.

CREATE TABLE log_uploads (
    id                   INTEGER PRIMARY KEY,
    user_id              INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- Display name only: the base name the browser sent, sanitized. Never used as a path.
    filename             TEXT    NOT NULL CHECK (length(filename) BETWEEN 1 AND 255),
    format               TEXT    NOT NULL CHECK (format IN ('json', 'text')),
    size_bytes           INTEGER NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    -- total = successful + failed. Successful records are stored in logs;
    -- unstructured_records is the subset stored without a recognized format.
    total_records        INTEGER NOT NULL DEFAULT 0 CHECK (total_records >= 0),
    successful_records   INTEGER NOT NULL DEFAULT 0 CHECK (successful_records >= 0),
    failed_records       INTEGER NOT NULL DEFAULT 0 CHECK (failed_records >= 0),
    unstructured_records INTEGER NOT NULL DEFAULT 0 CHECK (unstructured_records BETWEEN 0 AND successful_records),
    status               TEXT    NOT NULL DEFAULT 'processing'
                                 CHECK (status IN ('processing', 'completed', 'completed_with_errors', 'failed')),
    error_message        TEXT,
    uploaded_at          TEXT    NOT NULL,
    completed_at         TEXT,
    CHECK (total_records = successful_records + failed_records)
);

CREATE INDEX idx_log_uploads_user_uploaded ON log_uploads (user_id, uploaded_at);
CREATE INDEX idx_log_uploads_status        ON log_uploads (status);

CREATE TABLE logs (
    id          INTEGER PRIMARY KEY,
    upload_id   INTEGER NOT NULL REFERENCES log_uploads (id) ON DELETE CASCADE,
    user_id     INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- Line in the file (record position for top-level JSON arrays).
    line_number INTEGER NOT NULL CHECK (line_number > 0),
    -- UTC, database.TimeLayout; NULL when the record has no recognizable time.
    timestamp   TEXT,
    -- NULL when the record has no recognizable severity.
    level       TEXT    CHECK (level IN ('DEBUG', 'INFO', 'WARN', 'ERROR', 'FATAL')),
    message     TEXT    NOT NULL,
    service     TEXT,
    component   TEXT,
    source      TEXT,
    raw_content TEXT    NOT NULL,
    -- 0 when no known format matched and the line was stored as-is.
    structured  INTEGER NOT NULL DEFAULT 1 CHECK (structured IN (0, 1)),
    created_at  TEXT    NOT NULL
);

CREATE INDEX idx_logs_upload_id         ON logs (upload_id, line_number);
CREATE INDEX idx_logs_user_timestamp    ON logs (user_id, timestamp);
CREATE INDEX idx_logs_user_level_time   ON logs (user_id, level, timestamp);
CREATE INDEX idx_logs_user_service_time ON logs (user_id, service, timestamp);

-- Records that could not be stored (malformed JSON, overlong lines, ...).
CREATE TABLE parse_errors (
    id          INTEGER PRIMARY KEY,
    upload_id   INTEGER NOT NULL REFERENCES log_uploads (id) ON DELETE CASCADE,
    line_number INTEGER NOT NULL CHECK (line_number > 0),
    reason      TEXT    NOT NULL,
    raw_excerpt TEXT    NOT NULL
);

CREATE INDEX idx_parse_errors_upload ON parse_errors (upload_id, line_number);
