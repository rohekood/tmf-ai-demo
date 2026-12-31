-- No-op since the seed content moved out of the migrations (task real-seed-out-of-migrations):
-- this file used to insert the three demo policies router-requires-access, single-access-line and
-- one-device-per-order. It is kept, not deleted or renumbered, because databases that applied it
-- store version 3 and golang-migrate fails on a missing version. Databases that already ran the
-- INSERT keep the rows (they are ordinary policies: edit, deactivate or delete them through the
-- API); a new database starts with no policy. The same rows, idempotently, are loaded by
-- scripts/seed/seed-reference-data.sh policies (docs/architecture/MIGRATIONS.md s.2).
SELECT 1;
