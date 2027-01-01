-- Appointment notifications (evt.appointment.booked, evt.workorder.completed): a message is now about an
-- order, a bill or an appointment. The unique key per appointment and type is, like the ones per order and
-- per bill, what makes the consumer idempotent whatever the number of redeliveries or replicas. It is
-- keyed by the appointment, not by the order: an order can have several appointments over its life (a
-- cancelled visit is booked again), and each is notified. NULLs are distinct in a unique key, so each key
-- only constrains its own kind of message. An older image keeps working after this file: it writes order
-- and bill messages only, which the widened CHECK accepts.

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

ALTER TABLE communication_messages ADD COLUMN appointment_id uuid;
ALTER TABLE communication_messages ADD CONSTRAINT communication_messages_appointment_type_key UNIQUE (appointment_id, type);
ALTER TABLE communication_messages DROP CONSTRAINT communication_messages_one_subject;
ALTER TABLE communication_messages ADD CONSTRAINT communication_messages_one_subject
    CHECK (num_nonnulls(order_id, bill_id, appointment_id) = 1);
