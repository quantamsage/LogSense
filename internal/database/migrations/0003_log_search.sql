-- Search and aggregation support for the log explorer and dashboard.

-- Normalized form of the message (numbers, IDs, IPs ... replaced by
-- placeholders) so "most frequent error messages" groups variants together.
-- Filled by the application on insert; NULL for rows written before this
-- migration until the startup backfill has run (queries fall back to message).
ALTER TABLE logs ADD COLUMN message_pattern TEXT;

CREATE INDEX idx_logs_user_component_time ON logs (user_id, component, timestamp);
CREATE INDEX idx_logs_user_upload_time    ON logs (user_id, upload_id, timestamp);

-- Full-text index over message and raw line. The trigram tokenizer turns
-- every query of 3+ characters into a case-insensitive substring match, which
-- is what people expect when searching logs ("req-1043", "timeout", "/api/").
-- External content: the text lives only in logs; this table holds the index.
CREATE VIRTUAL TABLE logs_fts USING fts5(
    message,
    raw_content,
    content = 'logs',
    content_rowid = 'id',
    tokenize = 'trigram'
);

-- Keep the index in sync. These also fire for ON DELETE CASCADE deletes.
CREATE TRIGGER logs_fts_insert AFTER INSERT ON logs BEGIN
    INSERT INTO logs_fts (rowid, message, raw_content) VALUES (new.id, new.message, new.raw_content);
END;

CREATE TRIGGER logs_fts_delete AFTER DELETE ON logs BEGIN
    INSERT INTO logs_fts (logs_fts, rowid, message, raw_content)
    VALUES ('delete', old.id, old.message, old.raw_content);
END;

CREATE TRIGGER logs_fts_update AFTER UPDATE OF message, raw_content ON logs BEGIN
    INSERT INTO logs_fts (logs_fts, rowid, message, raw_content)
    VALUES ('delete', old.id, old.message, old.raw_content);
    INSERT INTO logs_fts (rowid, message, raw_content) VALUES (new.id, new.message, new.raw_content);
END;

-- Index rows stored before this migration.
INSERT INTO logs_fts (logs_fts) VALUES ('rebuild');
