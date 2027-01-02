-- LOSSY: this rollback deletes every appointment notification row (appointment_id IS NOT NULL) because
-- those rows have no order_id or bill_id and cannot satisfy the restored CHECK. Their send history is
-- gone; after re-applying the up migration a replayed evt.appointment.booked sends the message again.

-- Fail fast instead of stalling behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

DELETE FROM communication_messages WHERE appointment_id IS NOT NULL;
ALTER TABLE communication_messages DROP CONSTRAINT communication_messages_one_subject;
ALTER TABLE communication_messages ADD CONSTRAINT communication_messages_one_subject CHECK ((order_id IS NULL) <> (bill_id IS NULL));
ALTER TABLE communication_messages DROP CONSTRAINT communication_messages_appointment_type_key;
ALTER TABLE communication_messages DROP COLUMN appointment_id;
