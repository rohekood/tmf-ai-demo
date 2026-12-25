-- Lossy: shifts, coverage areas and the places of the bookings are dropped.
ALTER TABLE appointments DROP COLUMN place_postcode;
ALTER TABLE appointments DROP COLUMN place_city;
DROP TABLE technician_areas;
DROP TABLE technician_shifts;
