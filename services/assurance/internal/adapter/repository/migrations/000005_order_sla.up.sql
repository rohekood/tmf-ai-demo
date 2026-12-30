-- TMF623 order level SLA clock (gap-025-assurance-b2b-order-sla): one clock per B2B product order,
-- from the order being placed to its fulfilment. order_id is unique, so a redelivered event starts
-- nothing and an ended clock is never reopened. The audit trigger covers the table (row_to_json).
CREATE TABLE order_slas (
    id          uuid PRIMARY KEY,
    order_id    uuid NOT NULL,
    saga_id     text NOT NULL DEFAULT '',
    customer_id text NOT NULL,
    status      text NOT NULL
        CONSTRAINT order_slas_status_check CHECK (status IN ('open', 'fulfilled', 'cancelled')),
    placed_at   timestamptz NOT NULL,
    due_at      timestamptz NOT NULL,
    closed_at   timestamptz,
    breached_at timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT order_slas_order_id_key UNIQUE (order_id)
);
-- What the monitor scans: open, unmarked clocks by due date.
CREATE INDEX order_slas_due_idx ON order_slas (due_at) WHERE breached_at IS NULL AND status = 'open';

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON order_slas
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
