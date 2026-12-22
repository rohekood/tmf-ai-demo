-- The user (X-User-ID, an Auth0 sub: text, not a uuid) that started the saga.
-- Reply events from the providers carry no user, so the saga remembers it and
-- stamps it on every command and status event it writes to the outbox; the
-- BFF routes events to /ws/events by it. '' for sagas started before this.
-- Idempotent, like the other migrations.
ALTER TABLE saga_instances ADD COLUMN IF NOT EXISTS user_id TEXT NOT NULL DEFAULT '';
