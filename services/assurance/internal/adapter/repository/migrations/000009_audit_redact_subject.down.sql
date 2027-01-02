-- Fail fast instead of stalling a replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

DROP FUNCTION IF EXISTS audit.redact_subject(text, text);
DROP FUNCTION IF EXISTS audit.redact_row(jsonb, jsonb, jsonb, text, text);
