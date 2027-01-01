-- Audit redaction of expired qualification sessions (retention job, PERSONAL_DATA.md 3.8).
-- audit.redact_subject (000010) finds a session by its customer_id, so it cannot reach the
-- anonymous sessions (customer_id NULL) the retention job deletes, whose audit copies hold the
-- typed street address. audit.redact_sessions(p_ids, p_tombstones) finds the audit rows of a
-- qualification_sessions row by the row's own id, in ONE pass over audit.logged_actions for the
-- whole batch (p_ids[i] is replaced by p_tombstones[i]), and redacts them in place with
-- audit.redact_row (000010): it keeps only id (the tombstone), status, created_at and expires_at
-- (the same whitelist as the erase: address, qualified_offers and customer_id are dropped), marks
-- the row "redacted": true and nulls query. It never deletes and leaves other tables alone. No
-- index is added: an expression index would tax every audit insert of the service to speed up a
-- background job. Run it AFTER the delete, in the same transaction: the audit trigger has copied
-- the deleted rows by then.
SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION audit.redact_sessions(p_ids text[], p_tombstones text[]) RETURNS bigint
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $fn$
DECLARE
    v_keep constant jsonb := '["status","created_at","expires_at"]'::jsonb;
    v_id_keys constant jsonb := '["id"]'::jsonb;
    v_rows bigint;
BEGIN
    IF p_ids IS NULL OR p_tombstones IS NULL OR cardinality(p_ids) <> cardinality(p_tombstones) THEN
        RAISE EXCEPTION 'audit.redact_sessions: ids and tombstones must be two arrays of the same length';
    END IF;
    IF EXISTS (SELECT 1 FROM unnest(p_ids) AS s(v) WHERE s.v IS NULL OR s.v = '') THEN
        RAISE EXCEPTION 'audit.redact_sessions: a session id is blank';
    END IF;
    IF EXISTS (SELECT 1 FROM unnest(p_tombstones) AS t(v) WHERE t.v IS NULL OR t.v NOT LIKE 'erased-%') THEN
        RAISE EXCEPTION 'audit.redact_sessions: a tombstone id must start with erased-';
    END IF;
    WITH subj AS (
        SELECT u.id, u.tombstone FROM unnest(p_ids, p_tombstones) AS u(id, tombstone)
    ), hit AS (
        SELECT DISTINCT ON (a.ctid) a.ctid AS rid, s.id AS subject, s.tombstone
        FROM audit.logged_actions AS a
        JOIN subj AS s ON s.id = a.original_data ->> 'id' OR s.id = a.new_data ->> 'id'
        WHERE a.table_name = 'qualification_sessions'
        ORDER BY a.ctid
    )
    UPDATE audit.logged_actions AS a
    SET original_data = CASE WHEN a.original_data IS NULL THEN NULL
                             ELSE audit.redact_row(a.original_data, v_keep, v_id_keys, hit.subject, hit.tombstone) END,
        new_data      = CASE WHEN a.new_data IS NULL THEN NULL
                             ELSE audit.redact_row(a.new_data, v_keep, v_id_keys, hit.subject, hit.tombstone) END,
        query         = NULL
    FROM hit
    WHERE a.ctid = hit.rid;
    GET DIAGNOSTICS v_rows = ROW_COUNT;
    RETURN v_rows;
END
$fn$;

REVOKE ALL ON FUNCTION audit.redact_sessions(text[], text[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION audit.redact_sessions(text[], text[]) TO CURRENT_USER;
