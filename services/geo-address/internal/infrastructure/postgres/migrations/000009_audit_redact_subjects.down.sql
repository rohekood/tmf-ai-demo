SET LOCAL lock_timeout = '5s';
DROP FUNCTION IF EXISTS audit.redact_subjects(text[], text[]);
