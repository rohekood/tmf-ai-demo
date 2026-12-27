DELETE FROM communication_messages WHERE bill_id IS NOT NULL;
ALTER TABLE communication_messages DROP CONSTRAINT communication_messages_one_subject;
ALTER TABLE communication_messages DROP CONSTRAINT communication_messages_bill_type_key;
ALTER TABLE communication_messages DROP COLUMN bill_id;
ALTER TABLE communication_messages ALTER COLUMN order_id SET NOT NULL;
