-- Cancelling an appointment (docs/ARCHITECTURE.md s.6): a cancelled appointment and work order stay
-- as history (status cancelled) but no longer hold their slot. The plain UNIQUE (technician_id,
-- slot_start) of 000001 would keep the slot for ever, so it becomes a partial unique index over the
-- live appointments: it is still the double-booking guard (booking, rescheduling and racing the two
-- lose with a unique violation), and a slot is bookable again the moment its appointment is cancelled.
ALTER TABLE appointments DROP CONSTRAINT appointments_technician_slot_key;
CREATE UNIQUE INDEX appointments_technician_slot_live_key ON appointments (technician_id, slot_start)
    WHERE status <> 'cancelled';

ALTER TABLE appointments DROP CONSTRAINT appointments_status_check;
ALTER TABLE appointments ADD CONSTRAINT appointments_status_check
    CHECK (status IN ('confirmed', 'completed', 'cancelled'));
ALTER TABLE work_orders DROP CONSTRAINT work_orders_state_check;
ALTER TABLE work_orders ADD CONSTRAINT work_orders_state_check
    CHECK (state IN ('acknowledged', 'inProgress', 'completed', 'cancelled'));
