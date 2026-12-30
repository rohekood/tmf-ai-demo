-- A product order holds one live appointment (an installation visit): the BFF checked it before
-- booking, which two simultaneous bookings both pass. This partial unique index is the guard the
-- database enforces, over the appointments that are not cancelled (the same rows as the technician
-- and slot index of 000004): cancelling an appointment frees the order to book again. An
-- appointment without an order (order_id is '') is not limited.
--
-- It fails if the database already holds two live appointments of one order; there is no safe
-- automatic choice of which to cancel (each has a work order and a dispatch), so the migration
-- stops and an operator cancels the extra one first.
CREATE UNIQUE INDEX appointments_order_live_key ON appointments (order_id)
    WHERE order_id <> '' AND status <> 'cancelled';
