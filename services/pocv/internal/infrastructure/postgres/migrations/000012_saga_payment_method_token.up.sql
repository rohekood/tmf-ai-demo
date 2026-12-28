-- The provider token of the customer's payment method (tmf/pkg/paymenttoken), kept on the saga from
-- the checkout command until the PAYMENT step sends it to Account Payment, then cleared (and cleared
-- by the repository whenever the saga ends). NULL for a free cart, a quote handover, and every saga
-- started before this migration. It is not card data (the provider holds that) but anyone holding it
-- can ask the provider to charge the method, so it must not outlive its use:
-- the audit trigger copied the whole row into audit.logged_actions, so the audit function now leaves
-- the column out of the row it records. Idempotent, like the other migrations.
ALTER TABLE saga_instances ADD COLUMN IF NOT EXISTS payment_method_token TEXT;

CREATE OR REPLACE FUNCTION audit.if_modified_func() RETURNS trigger AS $body$
DECLARE
    audit_row audit.logged_actions;
    v_user text;
BEGIN
    IF TG_WHEN <> 'AFTER' THEN
        RAISE EXCEPTION 'audit.if_modified_func() must be fired as an AFTER trigger';
    END IF;

    v_user := current_setting('app.current_user', true);
    IF v_user IS NULL OR v_user = '' THEN
        v_user := session_user;
    END IF;

    audit_row = ROW(
        TG_TABLE_SCHEMA::text,
        TG_TABLE_NAME::text,
        v_user,
        clock_timestamp(),
        txid_current(),
        substring(TG_OP,1,1),
        NULL, NULL,
        current_query()
    );

    -- payment_method_token never goes into the audit trail.
    IF (TG_OP = 'UPDATE') THEN
        audit_row.original_data = row_to_json(OLD)::jsonb - 'payment_method_token';
        audit_row.new_data = row_to_json(NEW)::jsonb - 'payment_method_token';
    ELSIF (TG_OP = 'DELETE') THEN
        audit_row.original_data = row_to_json(OLD)::jsonb - 'payment_method_token';
    ELSIF (TG_OP = 'INSERT') THEN
        audit_row.new_data = row_to_json(NEW)::jsonb - 'payment_method_token';
    END IF;

    INSERT INTO audit.logged_actions VALUES (audit_row.*);
    RETURN NULL;
END;
$body$
LANGUAGE plpgsql
SECURITY DEFINER;
