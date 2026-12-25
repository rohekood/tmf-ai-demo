-- The charge records of the billing accounts (TMF678 AppliedCustomerBillingRate). Account Payment
-- keeps one billing account per customer, so customer_id names the account. Amounts are in cents.
--
-- One charge per order item and type: the unique key is what makes rating idempotent whatever the
-- number of redeliveries or replicas. item_key is the order item's id ("#<position>" for an item
-- without one).
CREATE TABLE charges (
    id          uuid PRIMARY KEY,
    customer_id text NOT NULL,
    order_id    uuid NOT NULL,
    item_key    text NOT NULL,
    offering_id text NOT NULL DEFAULT '',
    type        text NOT NULL CHECK (type IN ('recurring', 'oneTime')),
    quantity    bigint NOT NULL CHECK (quantity > 0),
    unit_minor  bigint NOT NULL CHECK (unit_minor >= 0),
    net_minor   bigint NOT NULL CHECK (net_minor > 0),
    tax_rate    numeric(5,4) NOT NULL CHECK (tax_rate >= 0 AND tax_rate <= 1),
    tax_minor   bigint NOT NULL CHECK (tax_minor >= 0),
    gross_minor bigint NOT NULL,
    currency    char(3) NOT NULL,
    billed      boolean NOT NULL DEFAULT false,
    rated_at    timestamptz NOT NULL,
    CONSTRAINT charges_gross_is_net_plus_tax CHECK (gross_minor = net_minor + tax_minor),
    CONSTRAINT charges_order_item_type_key UNIQUE (order_id, item_key, type)
);
CREATE INDEX charges_customer_idx ON charges (customer_id, rated_at DESC);
