-- WARNING: this rollback is lossy. It deletes every bill notification row (bill_id IS NOT NULL)
-- because those rows have no order_id and cannot satisfy the restored NOT NULL. Their send history
-- is gone; after re-applying the up migration a replayed evt.bill.issued sends the bill message again.
DELETE FROM communication_messages WHERE bill_id IS NOT NULL;
ALTER TABLE communication_messages DROP CONSTRAINT communication_messages_one_subject;
ALTER TABLE communication_messages DROP CONSTRAINT communication_messages_bill_type_key;
ALTER TABLE communication_messages DROP COLUMN bill_id;
ALTER TABLE communication_messages ALTER COLUMN order_id SET NOT NULL;
