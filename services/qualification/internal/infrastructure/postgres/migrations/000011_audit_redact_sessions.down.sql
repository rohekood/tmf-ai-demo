SET LOCAL lock_timeout = '5s';
DROP FUNCTION IF EXISTS audit.redact_sessions(text[], text[]);
