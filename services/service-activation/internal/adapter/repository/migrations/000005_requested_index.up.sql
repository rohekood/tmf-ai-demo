-- The resumer looks for commands still requested after the consumer gave up on them; the partial
-- index keeps that scan small however many finished rows there are. CREATE INDEX blocks writes
-- while it builds (the tables hold one row per RFS item), so a migration that cannot get its lock
-- fails fast instead of stalling every replica's startup (docs/architecture/MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

CREATE INDEX idx_activations_requested ON activations (updated_at) WHERE state = 'requested';
CREATE INDEX idx_deactivations_requested ON deactivations (updated_at) WHERE state = 'requested';
