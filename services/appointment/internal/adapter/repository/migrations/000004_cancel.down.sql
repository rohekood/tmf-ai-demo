-- The history of cancelled appointments has nowhere to live in the older schema: drop it.
DELETE FROM work_orders WHERE state = 'cancelled';
DELETE FROM appointments WHERE status = 'cancelled';

ALTER TABLE work_orders DROP CONSTRAINT work_orders_state_check;
ALTER TABLE work_orders ADD CONSTRAINT work_orders_state_check
    CHECK (state IN ('acknowledged', 'inProgress', 'completed'));
ALTER TABLE appointments DROP CONSTRAINT appointments_status_check;
ALTER TABLE appointments ADD CONSTRAINT appointments_status_check
    CHECK (status IN ('confirmed', 'completed'));

DROP INDEX appointments_technician_slot_live_key;
ALTER TABLE appointments ADD CONSTRAINT appointments_technician_slot_key UNIQUE (technician_id, slot_start);
