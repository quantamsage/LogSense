-- Search and aggregation support for the log explorer and dashboard.

-- Normalized form of the message (numbers, IDs, IPs ... replaced by
-- placeholders) so "most frequent error messages" groups variants together.
-- Filled by the application on insert; NULL for rows written before this
-- migration until the startup backfill has run (queries fall back to message).
ALTER TABLE logs ADD COLUMN message_pattern TEXT;

CREATE INDEX idx_logs_user_component_time ON logs (user_id, component, timestamp);
CREATE INDEX idx_logs_user_upload_time    ON logs (user_id, upload_id, timestamp);

-- Full-text index for message search. The trigram tokenizer turns every query
-- of 3+ characters into a case-insensitive substring match, which is what
-- people expect when searching logs ("req-1043", "timeout", "/api/").
--
-- One searchable text per entry: the raw line when it already contains the
-- message (plain-text logs), otherwise message + raw line (JSON logs, where
-- the raw line holds extra fields such as request IDs but escapes the
-- message). Indexing one column instead of two roughly halves the cost of
-- trigram indexing at upload time.
--
-- Contentless (the text lives only in logs) with contentless_delete so rows
-- can be removed by rowid alone.
CREATE VIRTUAL TABLE logs_fts USING fts5(
    text,
    content = '',
    contentless_delete = 1,
    tokenize = 'trigram'
);

-- Keep the index in sync. These also fire for ON DELETE CASCADE deletes.
CREATE TRIGGER logs_fts_insert AFTER INSERT ON logs BEGIN
    INSERT INTO logs_fts (rowid, text) VALUES (new.id,
        CASE WHEN instr(new.raw_content, new.message) > 0 THEN new.raw_content
             ELSE new.message || char(10) || new.raw_content END);
END;

CREATE TRIGGER logs_fts_delete AFTER DELETE ON logs BEGIN
    DELETE FROM logs_fts WHERE rowid = old.id;
END;

CREATE TRIGGER logs_fts_update AFTER UPDATE OF message, raw_content ON logs BEGIN
    DELETE FROM logs_fts WHERE rowid = old.id;
    INSERT INTO logs_fts (rowid, text) VALUES (new.id,
        CASE WHEN instr(new.raw_content, new.message) > 0 THEN new.raw_content
             ELSE new.message || char(10) || new.raw_content END);
END;

-- Index rows stored before this migration.
INSERT INTO logs_fts (rowid, text)
SELECT id, CASE WHEN instr(raw_content, message) > 0 THEN raw_content
                ELSE message || char(10) || raw_content END
FROM logs;
