SET LOCAL lock_timeout = '5s';

DROP FUNCTION IF EXISTS audit.redact_subject(text, text);
DROP FUNCTION IF EXISTS audit.redact_row(jsonb, jsonb, jsonb, text, text);
