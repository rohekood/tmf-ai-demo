-- A billing account follows its customer's lifecycle (TMF666 BillingAccount.state): active, inactive
-- (the customer is suspended) and closed (the customer is closed or deleted; the account is never
-- removed, payments reference it).
ALTER TABLE billing_accounts DROP CONSTRAINT billing_accounts_state_check;
ALTER TABLE billing_accounts ADD CONSTRAINT billing_accounts_state_check CHECK (state IN ('active', 'inactive', 'closed'));

-- name_derived is true while the account's name is the one the service made up (from the customer's
-- name, or after the customer id) and false once a client chose it with POST: only a derived name is
-- renamed when the customer is renamed. Accounts that exist already are derived when they carry a
-- name of the shape the service makes up.
ALTER TABLE billing_accounts ADD COLUMN name_derived BOOLEAN NOT NULL DEFAULT false;
UPDATE billing_accounts SET name_derived = true WHERE name LIKE 'Billing account of %';
