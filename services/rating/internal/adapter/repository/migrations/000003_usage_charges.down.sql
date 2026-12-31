-- LOSSY: deletes every usage charge (type 'usage'); order charges are kept. Back up first.
SET LOCAL lock_timeout = '5s';
DELETE FROM charges WHERE type = 'usage';
ALTER TABLE charges
    DROP CONSTRAINT charges_source_check,
    DROP CONSTRAINT charges_usage_id_key,
    DROP CONSTRAINT charges_type_check,
    DROP CONSTRAINT charges_net_minor_check;
ALTER TABLE charges
    DROP COLUMN usage_id,
    DROP COLUMN usage_type,
    DROP COLUMN usage_date,
    ALTER COLUMN order_id SET NOT NULL,
    ALTER COLUMN item_key SET NOT NULL,
    ADD CONSTRAINT charges_type_check CHECK (type IN ('recurring', 'oneTime')),
    ADD CONSTRAINT charges_net_minor_check CHECK (net_minor > 0);
