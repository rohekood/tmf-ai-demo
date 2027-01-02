SET LOCAL lock_timeout = '5s';
-- LOSSY: drops the claim time; an inProgress message is moved back to initial first so the previous
-- image (which does not know the state) sends it, accepting a repeat of a send that may have reached the customer.
UPDATE communication_messages SET state = 'initial' WHERE state = 'inProgress';
ALTER TABLE communication_messages DROP COLUMN claimed_at;
