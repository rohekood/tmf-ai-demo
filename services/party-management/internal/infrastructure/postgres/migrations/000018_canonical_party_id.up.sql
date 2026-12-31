-- Canonical party ids (PERSONAL_DATA.md 4.13, 3.2). The erase, the tombstone ledger and the
-- confirmation use the canonical form of a uuid id (lower case, hyphenated: erasure.CanonicalCustomerID),
-- and the service now canonicalises every party id it writes and matches. parties.id is a varchar and a
-- client may supply it on create, so rows written before can hold an id as it arrived (upper case, braced,
-- urn:uuid:, unhyphenated), which an erase by the canonical id would miss. This migration rewrites them
-- (parties, individuals, organizations, every child table, the related_party_id references, the ids in the
-- outbox payloads and the audit copies) and leaves a permanent safety net: BEFORE INSERT OR UPDATE OF
-- triggers set parties.id and related_parties.related_party_id to the canonical form, so no writer (a pod
-- of the previous release during a rolling deploy, a psql seed script, a person) can store another form.
-- The other id columns (individuals.id, organizations.id, party_id and owner_id of the child tables) are
-- foreign keys to parties.id, so a row of another form could not be inserted anyway: it fails the foreign
-- key check against the canonical parent. An id that is not a uuid is only trimmed.
--
-- A collision (two parties whose ids differ only in the form) aborts the migration with an error that
-- names the number of pairs and no id: two rows for one person cannot be merged by SQL (the data would be
-- the data of two records), so a person decides which to keep and deletes the other (party-management
-- ARCHITECTURE.md s.9), then the service is restarted. No id appears in the message, which is logged.
--
-- Irreversible data change (MIGRATIONS.md s.3): deploy in a maintenance window agreed with the owner, take
-- a backup right before (BACKUP_RESTORE.md); rolling back means restoring that backup, the down file does
-- not restore the old forms of the ids. Only the rows whose id is not canonical are touched, so a database
-- that already holds canonical ids changes nothing.
--
-- The audit triggers of parties, individuals and organizations are switched off for the rewrite (an audit
-- row per fixed row would copy the old id and the names again) and back on at the end; the audit copies are
-- rewritten in place. Cost: ALTER TABLE ... DISABLE TRIGGER takes a SHARE ROW EXCLUSIVE lock on the three
-- tables for the whole transaction, and the audit UPDATEs each scan audit.logged_actions once (filtered by
-- table_name, no index): measure on a realistic volume before the maintenance window. The triggers below
-- are bypassed by session_replication_role = replica and by DISABLE TRIGGER, as any trigger is.

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

-- The canonical form, IMMUTABLE, exactly what the Go side computes: domain.CanonicalPartyID =
-- erasure.CanonicalCustomerID(strings.TrimSpace(id)), and google/uuid v1.6.0 Parse. Parse accepts, by
-- byte length: 36 (dashed), 36+9 (a case-insensitive "urn:uuid:" prefix and the dashed form), 36+2
-- (any one byte before and after the dashed form: Parse drops the first byte and ignores the last,
-- braces are not checked; a multi-byte character at either end fails, so both must be ASCII) and 32
-- (hex only). Anything else is returned as trimmed. TrimSpace trims the Unicode White_Space set
-- (btrim of the same characters; \v is U+000B, which a Postgres E'' string has no escape for).
-- The search_path is pinned: the body uses pg_catalog only.
CREATE OR REPLACE FUNCTION canonical_party_id(id text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
SET search_path = pg_catalog, pg_temp
AS $fn$
    SELECT CASE
        WHEN t ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN lower(t)
        WHEN t ~ '^[uU][rR][nN]:[uU][uU][iI][dD]:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN lower(substr(t, 10))
        WHEN t ~ '^[\x01-\x7f][0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}[\x01-\x7f]$' THEN lower(substr(t, 2, 36))
        WHEN t ~ '^[0-9a-fA-F]{32}$' THEN lower(substr(t, 1, 8) || '-' || substr(t, 9, 4) || '-' || substr(t, 13, 4) || '-' || substr(t, 17, 4) || '-' || substr(t, 21))
        ELSE t
    END
    FROM (SELECT btrim(id, E' \t\n\u000b\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000') AS t) AS s
$fn$;

-- The trigger functions call canonical_party_id unqualified and pin the search_path to the one this
-- migration runs with (SET ... FROM CURRENT): the helper is found where it was created, whatever schema the
-- deployment uses, and the lookup cannot be redirected later by a schema a role creates. Neither hard-codes
-- a schema name. They run as the invoker and touch nothing but NEW.
CREATE OR REPLACE FUNCTION canonicalise_party_id() RETURNS trigger
LANGUAGE plpgsql
SET search_path FROM CURRENT
AS $fn$
BEGIN
    NEW.id := canonical_party_id(NEW.id);
    RETURN NEW;
END
$fn$;

CREATE OR REPLACE FUNCTION canonicalise_related_party_id() RETURNS trigger
LANGUAGE plpgsql
SET search_path FROM CURRENT
AS $fn$
BEGIN
    NEW.related_party_id := canonical_party_id(NEW.related_party_id);
    RETURN NEW;
END
$fn$;

DO $check$
DECLARE
    pairs bigint;
BEGIN
    SELECT count(*) INTO pairs
    FROM parties a JOIN parties b ON a.id < b.id AND canonical_party_id(a.id) = canonical_party_id(b.id);
    IF pairs > 0 THEN
        RAISE EXCEPTION 'canonical party ids: % pair(s) of parties differ only in the form of their id; resolve them by hand (party-management ARCHITECTURE.md s.9)', pairs;
    END IF;
END
$check$;

ALTER TABLE parties DISABLE TRIGGER audit_trigger;
ALTER TABLE individuals DISABLE TRIGGER audit_trigger;
ALTER TABLE organizations DISABLE TRIGGER audit_trigger;

-- The parent rows first (copies under the canonical id), then the children are pointed at them, then the
-- old rows go. Nothing is deleted while a child still names it (ON DELETE CASCADE).
INSERT INTO parties (id, type, href, created_at, updated_at, status)
SELECT canonical_party_id(id), type, href, created_at, updated_at, status FROM parties WHERE id <> canonical_party_id(id);

INSERT INTO individuals (id, given_name, family_name, middle_name, birth_date, gender)
SELECT canonical_party_id(id), given_name, family_name, middle_name, birth_date, gender FROM individuals WHERE id <> canonical_party_id(id);

INSERT INTO organizations (id, trading_name, is_legal_entity, organization_type)
SELECT canonical_party_id(id), trading_name, is_legal_entity, organization_type FROM organizations WHERE id <> canonical_party_id(id);

UPDATE party_contact_mediums SET party_id = canonical_party_id(party_id) WHERE party_id <> canonical_party_id(party_id);
UPDATE identifications SET party_id = canonical_party_id(party_id) WHERE party_id <> canonical_party_id(party_id);
UPDATE related_parties SET party_id = canonical_party_id(party_id) WHERE party_id <> canonical_party_id(party_id);
UPDATE party_characteristics SET party_id = canonical_party_id(party_id) WHERE party_id <> canonical_party_id(party_id);
UPDATE external_references SET party_id = canonical_party_id(party_id) WHERE party_id <> canonical_party_id(party_id);
UPDATE party_tax_exemptions SET party_id = canonical_party_id(party_id) WHERE party_id <> canonical_party_id(party_id);
UPDATE party_attachments SET owner_id = canonical_party_id(owner_id) WHERE owner_id <> canonical_party_id(owner_id);
UPDATE attachment_contents SET party_id = canonical_party_id(party_id) WHERE party_id <> canonical_party_id(party_id);

DELETE FROM individuals WHERE id <> canonical_party_id(id);
DELETE FROM organizations WHERE id <> canonical_party_id(id);
DELETE FROM parties WHERE id <> canonical_party_id(id);

-- The references of one party to another (no foreign key): the erase of a person finds the rows that name
-- them by this column.
UPDATE related_parties SET related_party_id = canonical_party_id(related_party_id)
WHERE related_party_id <> canonical_party_id(related_party_id);

-- The ids in the outbox payloads: the erase scrubs the rows that name the party by payload ->> 'id' and by
-- the relatedPartyId of a related party (every status, so a pending row too).
UPDATE outbox_events
SET payload = jsonb_set(payload, '{id}', to_jsonb(canonical_party_id(payload ->> 'id')))
WHERE jsonb_typeof(payload -> 'id') = 'string'
  AND payload ->> 'id' <> canonical_party_id(payload ->> 'id');

UPDATE outbox_events
SET payload = jsonb_set(payload, '{relatedParties}', (
    SELECT jsonb_agg(
               CASE WHEN jsonb_typeof(e.item -> 'relatedPartyId') = 'string'
                    THEN jsonb_set(e.item, '{relatedPartyId}', to_jsonb(canonical_party_id(e.item ->> 'relatedPartyId')))
                    ELSE e.item END
               ORDER BY e.ord)
    FROM jsonb_array_elements(payload -> 'relatedParties') WITH ORDINALITY AS e(item, ord)))
WHERE jsonb_typeof(payload -> 'relatedParties') = 'array'
  AND EXISTS (
      SELECT 1 FROM jsonb_array_elements(payload -> 'relatedParties') AS e(item)
      WHERE jsonb_typeof(e.item -> 'relatedPartyId') = 'string'
        AND e.item ->> 'relatedPartyId' <> canonical_party_id(e.item ->> 'relatedPartyId'));

-- The audit copies. audit.redact_subject matches the id exactly, and so does its actor pseudonymisation
-- (audit.user_name equal to the erased person's id), so a user_name that is a uuid in another form (a
-- person's own write, recorded by an earlier release) is rewritten too. Any other actor name is left.
UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{id}', to_jsonb(canonical_party_id(original_data ->> 'id')))
WHERE table_name IN ('parties', 'individuals', 'organizations')
  AND original_data ->> 'id' IS NOT NULL
  AND original_data ->> 'id' <> canonical_party_id(original_data ->> 'id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{id}', to_jsonb(canonical_party_id(new_data ->> 'id')))
WHERE table_name IN ('parties', 'individuals', 'organizations')
  AND new_data ->> 'id' IS NOT NULL
  AND new_data ->> 'id' <> canonical_party_id(new_data ->> 'id');

UPDATE audit.logged_actions
SET user_name = canonical_party_id(user_name)
WHERE table_name IN ('parties', 'individuals', 'organizations')
  AND user_name <> canonical_party_id(user_name)
  AND canonical_party_id(user_name) ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$';

ALTER TABLE parties ENABLE TRIGGER audit_trigger;
ALTER TABLE individuals ENABLE TRIGGER audit_trigger;
ALTER TABLE organizations ENABLE TRIGGER audit_trigger;

-- The permanent safety net (see the header). Named so that it fires before any other BEFORE trigger.
DROP TRIGGER IF EXISTS a_canonical_party_id ON parties;
CREATE TRIGGER a_canonical_party_id BEFORE INSERT OR UPDATE OF id ON parties
    FOR EACH ROW EXECUTE FUNCTION canonicalise_party_id();
DROP TRIGGER IF EXISTS a_canonical_related_party_id ON related_parties;
CREATE TRIGGER a_canonical_related_party_id BEFORE INSERT OR UPDATE OF related_party_id ON related_parties
    FOR EACH ROW EXECUTE FUNCTION canonicalise_related_party_id();
