-- Account credit (owner decision 2026-12-28): a bill that owes the customer money (a negative amount
-- due: credit notes outweigh the charges) leaves a credit balance on the customer's account, and the
-- next bill of the same currency takes it over whole, so it offsets what that bill asks.
--
-- carried_credit_minor is what a bill took over; carried_to_bill_id marks the bill whose own balance
-- was taken over, and is set once (the conditional update in the repository refuses a second carry,
-- so a balance offsets one later bill only). A balance that outweighs the later bill is carried on by
-- that bill's own negative amount due, so it is never lost.
ALTER TABLE bills ADD COLUMN carried_credit_minor bigint NOT NULL DEFAULT 0 CHECK (carried_credit_minor >= 0);
ALTER TABLE bills ADD COLUMN carried_to_bill_id uuid NULL REFERENCES bills (id);
ALTER TABLE bills ADD CONSTRAINT bills_carried_to_other CHECK (carried_to_bill_id IS NULL OR carried_to_bill_id <> id);
CREATE INDEX bills_carried_to_idx ON bills (carried_to_bill_id) WHERE carried_to_bill_id IS NOT NULL;
