-- Reversal of the charges of a cancelled product order (TMF622 cancelProductOrder,
-- gap-025-rating-reverse-on-cancel). A reversal is a record beside the charge, never a change or a
-- delete of it: the charge keeps its amounts (invoicing may have billed it already and credits it
-- by a credit note). charge_id is the primary key, so reversing is idempotent per charge whatever
-- the number of redeliveries or replicas.
--
-- The foreign key needs a lock on charges: fail fast instead of queueing behind a long transaction
-- (docs/architecture/MIGRATIONS.md s.3). Old code stays safe: it never reads or writes the table.
SET LOCAL lock_timeout = '5s';
CREATE TABLE charge_reversals (
    charge_id   uuid PRIMARY KEY REFERENCES charges (id),
    order_id    uuid NOT NULL,
    reversed_at timestamptz NOT NULL
);
CREATE INDEX charge_reversals_order_idx ON charge_reversals (order_id);
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON charge_reversals
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
