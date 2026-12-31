-- No-op since the seed content moved out of the migrations (task real-seed-out-of-migrations):
-- migrations are schema only, catalog data belongs to the operator. This file used to insert the
-- broadband specifications CFS_HSI and RFS_GPON and the relationship between them. It is kept, not
-- deleted or renumbered, because every database that applied it stores version 2 and
-- golang-migrate fails on a missing version. Databases that already ran the INSERTs keep those
-- rows (nothing here removes them); a new database starts with an empty catalog. The same rows,
-- idempotently, are loaded by scripts/seed/seed-reference-data.sh service-specs (see
-- docs/architecture/MIGRATIONS.md s.2, "removing fixture data from an applied file").
SELECT 1;
