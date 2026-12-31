-- No-op since the seed content moved out of the migrations (task real-seed-out-of-migrations):
-- this file used to insert the RFS_CPE specification and link it to PO_WIFI6_ROUTER. It is kept,
-- not deleted or renumbered, because databases that applied it store version 6 and golang-migrate
-- fails on a missing version. Databases that already ran the INSERTs keep those rows; a new
-- database starts empty. RFS_CPE is loaded by scripts/seed/seed-reference-data.sh service-specs,
-- and the offering link is made by scripts/seed/seed-catalog.sh with the offering's real id
-- (docs/architecture/MIGRATIONS.md s.2).
SELECT 1;
