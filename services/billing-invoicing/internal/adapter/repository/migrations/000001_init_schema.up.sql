-- The customer bills of the billing accounts (TMF678 CustomerBill) and their lines. A billing
-- account is named by the id Rating puts on its charges (the customer id: Account Payment keeps one
-- account per customer). Amounts are in cents.
--
-- One bill per (billing account, period, currency): the unique key is what makes a bill run
-- idempotent however often or concurrently it is triggered. One bill line per charge: the unique
-- charge_id is what makes a charge appear on exactly one bill, whatever periods are run.
CREATE TABLE bills (
    id                 uuid PRIMARY KEY,
    billing_account_id text NOT NULL,
    period             text NOT NULL CHECK (period ~ '^[0-9]{4}-(0[1-9]|1[0-2])$'),
    period_start       timestamptz NOT NULL,
    period_end         timestamptz NOT NULL,
    currency           char(3) NOT NULL,
    net_minor          bigint NOT NULL CHECK (net_minor >= 0),
    tax_minor          bigint NOT NULL CHECK (tax_minor >= 0),
    gross_minor        bigint NOT NULL,
    state              text NOT NULL DEFAULT 'new',
    bill_date          timestamptz NOT NULL,
    CONSTRAINT bills_gross_is_net_plus_tax CHECK (gross_minor = net_minor + tax_minor),
    CONSTRAINT bills_account_period_currency_key UNIQUE (billing_account_id, period, currency)
);
CREATE INDEX bills_account_idx ON bills (billing_account_id, bill_date DESC);

CREATE TABLE bill_lines (
    id          uuid PRIMARY KEY,
    bill_id     uuid NOT NULL REFERENCES bills (id),
    position    integer NOT NULL CHECK (position >= 0),
    charge_id   uuid NOT NULL,
    type        text NOT NULL CHECK (type IN ('recurring', 'oneTime')),
    description text NOT NULL DEFAULT '',
    order_id    text NOT NULL DEFAULT '',
    item_id     text NOT NULL DEFAULT '',
    offering_id text NOT NULL DEFAULT '',
    quantity    bigint NOT NULL CHECK (quantity > 0),
    net_minor   bigint NOT NULL CHECK (net_minor >= 0),
    tax_rate    numeric(5,4) NOT NULL CHECK (tax_rate >= 0 AND tax_rate <= 1),
    tax_minor   bigint NOT NULL CHECK (tax_minor >= 0),
    gross_minor bigint NOT NULL,
    rated_at    timestamptz NOT NULL,
    CONSTRAINT bill_lines_gross_is_net_plus_tax CHECK (gross_minor = net_minor + tax_minor),
    CONSTRAINT bill_lines_charge_key UNIQUE (charge_id),
    CONSTRAINT bill_lines_position_key UNIQUE (bill_id, position)
);
