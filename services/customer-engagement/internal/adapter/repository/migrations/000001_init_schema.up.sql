-- TMF681 communication messages. One message per order and type: the unique key is what makes the
-- consumer idempotent, whatever the number of redeliveries or replicas.
CREATE TABLE communication_messages (
    id           uuid PRIMARY KEY,
    type         text NOT NULL,
    channel_type text NOT NULL,
    state        text NOT NULL,
    subject      text NOT NULL,
    content      text NOT NULL,
    customer_id  text NOT NULL,
    order_id     uuid NOT NULL,
    created_at   timestamptz NOT NULL,
    send_time    timestamptz,
    CONSTRAINT communication_messages_order_type_key UNIQUE (order_id, type)
);
CREATE INDEX communication_messages_customer_idx ON communication_messages (customer_id, created_at DESC);

-- TMF658 loyalty accounts: one per customer, the balance is the sum of its accruals.
CREATE TABLE loyalty_accounts (
    id          uuid PRIMARY KEY,
    customer_id text NOT NULL UNIQUE,
    balance     bigint NOT NULL DEFAULT 0 CHECK (balance >= 0),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- The ledger. One accrual per order: the unique key is the idempotency of the points.
CREATE TABLE loyalty_accruals (
    id          uuid PRIMARY KEY,
    customer_id text NOT NULL,
    order_id    uuid NOT NULL,
    points      bigint NOT NULL CHECK (points >= 0),
    basis       numeric(20,2) NOT NULL,
    currency    text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL,
    CONSTRAINT loyalty_accruals_order_key UNIQUE (order_id)
);
