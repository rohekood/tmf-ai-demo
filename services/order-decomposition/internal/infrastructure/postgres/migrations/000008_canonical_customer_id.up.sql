-- Canonical customer ids (PERSONAL_DATA.md 4.13). The erase, the tombstone ledger and the
-- confirmation use the canonical form of a uuid customer id (lower case, hyphenated:
-- erasure.CanonicalCustomerID), and the use case stores that form. Decompositions stored before may
-- hold a uuid customer id as it arrived (upper case, braced, urn:uuid: or unhyphenated), in
-- decompositions.customer_id, in decompositions.service_order ->> 'customerId', in the payload of
-- outbox_events (customerId, and serviceOrder.customerId of the nothing-to-fulfil state change), in the
-- headers of outbox_events (user and X-User-ID, when the customer acted) and in the audit copies,
-- which an erase by the canonical id would miss. This migration rewrites them and leaves a permanent
-- safety net: BEFORE INSERT OR UPDATE triggers canonicalise the ids of decompositions and
-- outbox_events, so no writer (a pod of the previous release during a rolling deploy, a psql script, a
-- person) can store another form. The AFTER audit trigger then sees the canonical id. The statements
-- are idempotent.
--
-- The SQL form is exactly erasure.CanonicalCustomerID, which does not trim: anything that is not a
-- uuid is left as it is (the use case does not trim either, so Go and SQL agree on every input).
--
-- The audit copies are rewritten in place as well: audit.redact_subject matches the id exactly, and
-- so does its actor pseudonymisation (audit.user_name equal to the erased customer's id), so a
-- user_name that is a uuid in another form (a customer's own order, recorded as the actor by an
-- earlier release) is rewritten to the canonical form too. Any other actor name is left as it is.
-- The same holds for the outbox headers: only a user that is a uuid is rewritten.
--
-- Irreversible data change (MIGRATIONS.md s.3): deploy in a maintenance window agreed with the owner,
-- take a backup right before (BACKUP_RESTORE.md); rolling back means restoring that backup, the down
-- file does not restore the old forms of the ids. Only the rows whose id is not canonical are
-- touched, so a database that already holds canonical ids changes nothing. The canonical ids are
-- valid for the previous release of the code.
--
-- The audit trigger is switched off for the rewrite of decompositions (an audit row per fixed row
-- would copy the old id again). Cost: the audit UPDATEs each scan audit.logged_actions once
-- (filtered by table_name, no index), the outbox UPDATE scans outbox_events once, and ALTER TABLE ...
-- DISABLE TRIGGER takes a SHARE ROW EXCLUSIVE lock on decompositions for the whole transaction:
-- measure the scans on a realistic volume before the maintenance window.

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

-- The canonical form, IMMUTABLE, exactly what the Go side computes (erasure.CanonicalCustomerID): by
-- byte length 36 (hyphenated), 38 ({hyphenated}), 45 (urn:uuid: in any case and hyphenated) and 32
-- (hex only). Anything else is returned as it is. The search_path is pinned: the body uses pg_catalog only.
CREATE OR REPLACE FUNCTION canonical_customer_id(id text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
SET search_path = pg_catalog, pg_temp
AS $fn$
    SELECT CASE
        WHEN id ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN lower(id)
        WHEN id ~ '^[uU][rR][nN]:[uU][uU][iI][dD]:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN lower(substr(id, 10))
        WHEN id ~ '^\{[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\}$' THEN lower(substr(id, 2, 36))
        WHEN id ~ '^[0-9a-fA-F]{32}$' THEN lower(substr(id, 1, 8) || '-' || substr(id, 9, 4) || '-' || substr(id, 13, 4) || '-' || substr(id, 17, 4) || '-' || substr(id, 21))
        ELSE id
    END
$fn$;

-- The functions below call canonical_customer_id and have no pinned search_path and no schema prefix:
-- they are found the way the tables are, so a deployment that does not use the public schema is not
-- broken on every write. They run as the invoker and touch nothing but their argument.

-- An actor name (audit user_name, outbox header user): the canonical form when it is a uuid in any
-- form, otherwise as it is (staff and system names are never touched).
CREATE OR REPLACE FUNCTION canonical_actor_id(id text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $fn$
    SELECT CASE
        WHEN canonical_customer_id(id) ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN canonical_customer_id(id)
        ELSE id
    END
$fn$;

-- A service order (or a command payload that is one): its customerId in canonical form. Anything that
-- is not an object with a string customerId is returned as it is.
CREATE OR REPLACE FUNCTION canonical_customer_json(doc jsonb, path text[]) RETURNS jsonb
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $fn$
    SELECT CASE
        WHEN jsonb_typeof(doc #> path) = 'string' THEN jsonb_set(doc, path, to_jsonb(canonical_customer_id(doc #>> path)))
        ELSE doc
    END
$fn$;

-- The headers of an outbox row: user and X-User-ID, when they are a uuid.
CREATE OR REPLACE FUNCTION canonical_actor_headers(h jsonb) RETURNS jsonb
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $fn$
    SELECT CASE
        WHEN jsonb_typeof(h -> 'user') = 'string' THEN
            jsonb_set(h2, '{user}', to_jsonb(canonical_actor_id(h ->> 'user')))
        ELSE h2
    END
    FROM (SELECT CASE
              WHEN jsonb_typeof(h -> 'X-User-ID') = 'string' THEN jsonb_set(h, '{X-User-ID}', to_jsonb(canonical_actor_id(h ->> 'X-User-ID')))
              ELSE h
          END AS h2) AS s
$fn$;

CREATE OR REPLACE FUNCTION canonicalise_decomposition_customer_id() RETURNS trigger
LANGUAGE plpgsql
AS $fn$
BEGIN
    NEW.customer_id := canonical_customer_id(NEW.customer_id);
    NEW.service_order := canonical_customer_json(NEW.service_order, '{customerId}');
    RETURN NEW;
END
$fn$;

CREATE OR REPLACE FUNCTION canonicalise_outbox_customer_id() RETURNS trigger
LANGUAGE plpgsql
AS $fn$
BEGIN
    NEW.payload := canonical_customer_json(canonical_customer_json(NEW.payload, '{customerId}'), '{serviceOrder,customerId}');
    NEW.headers := canonical_actor_headers(NEW.headers);
    RETURN NEW;
END
$fn$;

ALTER TABLE decompositions DISABLE TRIGGER audit_trigger_decompositions;

UPDATE decompositions
SET customer_id = canonical_customer_id(customer_id),
    service_order = canonical_customer_json(service_order, '{customerId}')
WHERE customer_id <> canonical_customer_id(customer_id)
   OR service_order IS DISTINCT FROM canonical_customer_json(service_order, '{customerId}');

ALTER TABLE decompositions ENABLE TRIGGER audit_trigger_decompositions;

UPDATE outbox_events
SET payload = canonical_customer_json(canonical_customer_json(payload, '{customerId}'), '{serviceOrder,customerId}'),
    headers = canonical_actor_headers(headers)
WHERE payload IS DISTINCT FROM canonical_customer_json(canonical_customer_json(payload, '{customerId}'), '{serviceOrder,customerId}')
   OR headers IS DISTINCT FROM canonical_actor_headers(headers);

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name = 'decompositions'
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name = 'decompositions'
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> canonical_customer_id(new_data ->> 'customer_id');

-- A user_name that is a uuid in another form (never staff or system names, which are not uuids).
UPDATE audit.logged_actions
SET user_name = canonical_actor_id(user_name)
WHERE table_name = 'decompositions'
  AND user_name <> canonical_actor_id(user_name);

-- The permanent safety net (see the header). Named so that it fires before any other BEFORE trigger.
-- The outbox trigger fires on the columns the relay does not touch when it marks a row published.
DROP TRIGGER IF EXISTS a_canonical_customer_id ON decompositions;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id, service_order ON decompositions
    FOR EACH ROW EXECUTE FUNCTION canonicalise_decomposition_customer_id();

DROP TRIGGER IF EXISTS a_canonical_customer_id ON outbox_events;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF payload, headers ON outbox_events
    FOR EACH ROW EXECUTE FUNCTION canonicalise_outbox_customer_id();
