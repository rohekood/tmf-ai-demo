-- Drops the foreign key. Orphan aliases deleted by the up migration are not
-- restored (they were already unresolvable).
ALTER TABLE saga_aliases DROP CONSTRAINT IF EXISTS saga_aliases_saga_id_fkey;
