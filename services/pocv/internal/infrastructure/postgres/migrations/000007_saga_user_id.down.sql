-- Drops the recorded originating users; later events of running sagas lose their X-User-ID.
ALTER TABLE saga_instances DROP COLUMN IF EXISTS user_id;
