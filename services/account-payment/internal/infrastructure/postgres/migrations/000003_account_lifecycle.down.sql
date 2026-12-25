ALTER TABLE billing_accounts DROP COLUMN name_derived;
UPDATE billing_accounts SET state = 'active' WHERE state <> 'active';
ALTER TABLE billing_accounts DROP CONSTRAINT billing_accounts_state_check;
ALTER TABLE billing_accounts ADD CONSTRAINT billing_accounts_state_check CHECK (state IN ('active'));
