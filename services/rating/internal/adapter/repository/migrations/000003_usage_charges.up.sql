-- Usage charges (TMF635 usage rated by Pricing's answer): a charge of type 'usage' belongs to a
-- usage record of the usage source, not to an order. usage_id is that record's id and is unique:
-- rating a usage record is idempotent whatever the number of redeliveries or replicas. A usage
-- charge has no order and no item; an order charge has no usage columns (the check below).
ALTER TABLE charges
    ALTER COLUMN order_id DROP NOT NULL,
    ALTER COLUMN item_key DROP NOT NULL,
    ADD COLUMN usage_id text,
    ADD COLUMN usage_type text,
    ADD COLUMN usage_date timestamptz;
ALTER TABLE charges DROP CONSTRAINT charges_type_check;
ALTER TABLE charges
    ADD CONSTRAINT charges_type_check CHECK (type IN ('recurring', 'oneTime', 'usage')),
    ADD CONSTRAINT charges_usage_id_key UNIQUE (usage_id),
    ADD CONSTRAINT charges_source_check CHECK (
        (type = 'usage' AND usage_id IS NOT NULL AND usage_type IS NOT NULL AND usage_date IS NOT NULL
            AND order_id IS NULL AND item_key IS NULL)
        OR
        (type <> 'usage' AND order_id IS NOT NULL AND item_key IS NOT NULL
            AND usage_id IS NULL AND usage_type IS NULL AND usage_date IS NULL));
