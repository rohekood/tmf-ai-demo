SET LOCAL lock_timeout = '5s';
-- The periodic bill run (gap-025-invoicing-periodic-run): one row says that the bill run of the
-- billing account for the billing period (the calendar month "YYYY-MM") was made by the cycle, so
-- the next pass of the cycle does not ask Rating and Account Payment about the account again. The
-- row is written after a run that did not fail, whatever it found (created, alreadyBilled or
-- nothingToBill); an account whose run failed has no row and is tried again by the next pass.
-- It is a record of work done, not of what was billed: the bills and the unique charge ids of the
-- bill lines stay what makes a run idempotent, so a lost row only costs a repeated, empty run.
-- Additive: the previous release never reads or writes it.
CREATE TABLE bill_cycle_runs (
    billing_account_id text        NOT NULL,
    period             text        NOT NULL CHECK (period ~ '^[0-9]{4}-(0[1-9]|1[0-2])$'),
    state              text        NOT NULL CHECK (state IN ('created', 'alreadyBilled', 'nothingToBill')),
    bills              integer     NOT NULL DEFAULT 0 CHECK (bills >= 0),
    ran_at             timestamptz NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (billing_account_id, period)
);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON bill_cycle_runs
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
