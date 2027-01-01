SET LOCAL lock_timeout = '5s';
-- Dunning (real-dunning-overdue-bills): a bill that is still unpaid after its due date plus grace is
-- overdue, and this row is the record of that and of what was done about it. It is a table of its
-- own, not a state of the bill: TMF678 CustomerBill.state says what was paid (new, partiallyPaid,
-- settled) and has no overdue value, so bills.state is untouched.
--
--   overdue   past due plus grace and still owes money (overdue_at says since when)
--   resolved  owes nothing any more; a reversed payment moves it back to overdue
--
-- reminders_sent counts the reminders published (each moved by a compare-and-swap, so one per
-- number however many replicas run the worker) and suspension_requested_at stamps the request for
-- the customer's service to be suspended. Additive: the previous release never reads or writes it.
CREATE TABLE bill_dunning (
    bill_id                 uuid PRIMARY KEY REFERENCES bills (id),
    billing_account_id      text NOT NULL,
    state                   text NOT NULL CHECK (state IN ('overdue', 'resolved')),
    overdue_at              timestamptz NOT NULL,
    reminders_sent          integer NOT NULL DEFAULT 0 CHECK (reminders_sent >= 0),
    last_reminder_at        timestamptz,
    suspension_requested_at timestamptz,
    resolved_at             timestamptz,
    created_at              timestamptz NOT NULL DEFAULT now(),
    updated_at              timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT bill_dunning_resolved_chk CHECK ((state = 'resolved') = (resolved_at IS NOT NULL))
);
CREATE INDEX bill_dunning_open_idx ON bill_dunning (billing_account_id) WHERE state = 'overdue';

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON bill_dunning
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
