-- Bill notifications (evt.bill.issued): a message is now about an order or about a bill. The
-- unique key per bill and type is, like the one per order, what makes the consumer idempotent
-- whatever the number of redeliveries or replicas. NULLs are distinct in a unique key, so each key
-- only constrains its own kind of message.
ALTER TABLE communication_messages ALTER COLUMN order_id DROP NOT NULL;
ALTER TABLE communication_messages ADD COLUMN bill_id uuid;
ALTER TABLE communication_messages ADD CONSTRAINT communication_messages_bill_type_key UNIQUE (bill_id, type);
ALTER TABLE communication_messages ADD CONSTRAINT communication_messages_one_subject CHECK ((order_id IS NULL) <> (bill_id IS NULL));
