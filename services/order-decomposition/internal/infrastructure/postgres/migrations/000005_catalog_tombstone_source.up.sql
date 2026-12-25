-- Who wrote a tombstone. A delete event is authoritative: only a strictly newer update revives
-- it. A resync tombstone is an inference (the listings lacked the specification twice), stamped
-- at the replica's own last_update, so a listing carrying that same last_update proves it wrong
-- and revives it. Rows that exist already default to 'event' (the safe reading).
ALTER TABLE catalog_service_specifications
    ADD COLUMN tombstone_source text NOT NULL DEFAULT 'event'
    CONSTRAINT catalog_service_specifications_tombstone_source CHECK (tombstone_source IN ('event', 'resync'));
