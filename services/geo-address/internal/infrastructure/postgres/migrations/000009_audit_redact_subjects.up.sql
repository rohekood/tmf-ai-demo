-- Batch audit redaction: audit.redact_subjects(subjects, tombstones) does what audit.redact_subject
-- (000008) does for one subject, for many subjects in ONE pass over audit.logged_actions. The
-- retention pruner deleted up to 200 addresses per transaction and called redact_subject once per
-- id, so each batch scanned the audit table 200 times; this scans it once. No index is added: an
-- expression index on the id keys would tax every audit insert (every write of every table of the
-- service) to speed up a background job, and the table is append-only and grows.
-- p_subjects[i] is replaced by p_tombstones[i]. It reuses audit.redact_row and the whitelist of
-- 000008 (keep the two in step: regenerate 000008 with erasure.AuditRedactMigration and copy the
-- v_tables value here; TestBatchRedactionWhitelistMatchesSingle fails when they differ).
SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION audit.redact_subjects(p_subjects text[], p_tombstones text[]) RETURNS bigint
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $fn$
DECLARE
    v_tables constant jsonb := $cfg${"addresses":{"id_keys":["id"],"keep":["created_at","updated_at","last_seen_at"]}}$cfg$::jsonb;
    v_default_id_keys constant jsonb := '["customer_id"]'::jsonb;
    v_rows bigint;
BEGIN
    IF p_subjects IS NULL OR p_tombstones IS NULL
       OR cardinality(p_subjects) <> cardinality(p_tombstones) THEN
        RAISE EXCEPTION 'audit.redact_subjects: subjects and tombstones must be two arrays of the same length';
    END IF;
    IF EXISTS (SELECT 1 FROM unnest(p_subjects) AS s(v) WHERE s.v IS NULL OR s.v = '') THEN
        RAISE EXCEPTION 'audit.redact_subjects: a subject id is blank';
    END IF;
    IF EXISTS (SELECT 1 FROM unnest(p_tombstones) AS t(v) WHERE t.v IS NULL OR t.v NOT LIKE 'erased-%') THEN
        RAISE EXCEPTION 'audit.redact_subjects: a tombstone id must start with erased-';
    END IF;
    WITH subj AS (
        SELECT u.subject, u.tombstone FROM unnest(p_subjects, p_tombstones) AS u(subject, tombstone)
    ), hit AS (
        SELECT DISTINCT ON (a.ctid)
               a.ctid AS rid, c.keep, c.id_keys, s.subject, s.tombstone
        FROM audit.logged_actions AS a
        CROSS JOIN LATERAL (
            SELECT COALESCE(v_tables -> a.table_name -> 'keep', '[]'::jsonb) AS keep,
                   COALESCE(v_tables -> a.table_name -> 'id_keys', v_default_id_keys) AS id_keys
        ) AS c
        CROSS JOIN LATERAL (
            SELECT v.val
            FROM jsonb_array_elements_text(c.id_keys) AS k(name)
            CROSS JOIN LATERAL (VALUES (a.original_data ->> k.name), (a.new_data ->> k.name)) AS v(val)
        ) AS vals
        JOIN subj AS s ON s.subject = vals.val
        ORDER BY a.ctid
    )
    UPDATE audit.logged_actions AS a
    SET original_data = CASE WHEN a.original_data IS NULL THEN NULL
                             ELSE audit.redact_row(a.original_data, hit.keep, hit.id_keys, hit.subject, hit.tombstone) END,
        new_data      = CASE WHEN a.new_data IS NULL THEN NULL
                             ELSE audit.redact_row(a.new_data, hit.keep, hit.id_keys, hit.subject, hit.tombstone) END,
        query         = NULL
    FROM hit
    WHERE a.ctid = hit.rid;
    GET DIAGNOSTICS v_rows = ROW_COUNT;
    RETURN v_rows;
END
$fn$;

REVOKE ALL ON FUNCTION audit.redact_subjects(text[], text[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION audit.redact_subjects(text[], text[]) TO CURRENT_USER;
