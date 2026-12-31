-- NO-OP FOR THE DATA, deliberately (MIGRATIONS.md s.4): the up migration rewrote the party ids to the
-- canonical form; the original forms are not kept, so there is nothing to restore (rollback means restore
-- from the backup taken before the deploy). The canonical ids are valid for the previous release of the
-- code. Only the safety-net triggers and the functions are dropped, so a developer's database can walk
-- down and up again.
DROP TRIGGER IF EXISTS a_canonical_related_party_id ON related_parties;
DROP TRIGGER IF EXISTS a_canonical_party_id ON parties;
DROP FUNCTION IF EXISTS canonicalise_related_party_id();
DROP FUNCTION IF EXISTS canonicalise_party_id();
DROP FUNCTION IF EXISTS canonical_party_id(text);
