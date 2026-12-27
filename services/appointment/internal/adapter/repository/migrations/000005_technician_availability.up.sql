-- Per-technician availability (docs/ARCHITECTURE.md s.6): weekly recurring shifts and coverage
-- areas. Slot search and booking offer a technician only in a slot inside one of their shifts and
-- (when the request names a place) in an area they cover.
CREATE TABLE technician_shifts (
    technician_id text NOT NULL REFERENCES technicians (id),
    -- time.Weekday: 0 Sunday .. 6 Saturday, in UTC like the slot calendar.
    weekday       smallint NOT NULL CONSTRAINT technician_shifts_weekday_check CHECK (weekday BETWEEN 0 AND 6),
    -- Minutes since midnight UTC; end_minute 1440 is the end of the day.
    start_minute  smallint NOT NULL,
    end_minute    smallint NOT NULL,
    PRIMARY KEY (technician_id, weekday, start_minute),
    CONSTRAINT technician_shifts_window_check CHECK (start_minute >= 0 AND end_minute <= 1440 AND end_minute > start_minute)
);

-- A coverage area is a lower-case city or postcode without white space, or '*' for everywhere.
CREATE TABLE technician_areas (
    technician_id text NOT NULL REFERENCES technicians (id),
    area          text NOT NULL CONSTRAINT technician_areas_area_check CHECK (area <> ''),
    PRIMARY KEY (technician_id, area)
);
CREATE INDEX technician_areas_area_idx ON technician_areas (area);

-- Backfill, not a seed: a technician that already exists (a database upgraded from migration
-- 000004, whose technicians had no availability) keeps working Monday to Friday 08:00 to 16:00 UTC
-- (the calendar grid) everywhere, so nothing changes for them until an operator edits their
-- availability. On a new database there is no technician yet (see 000001) and these insert nothing.
INSERT INTO technician_shifts (technician_id, weekday, start_minute, end_minute)
    SELECT t.id, d, 480, 960 FROM technicians t, generate_series(1, 5) AS d;
INSERT INTO technician_areas (technician_id, area) SELECT id, '*' FROM technicians;

-- The city and postcode a booking named (empty when none), so a reschedule keeps to the same area.
ALTER TABLE appointments ADD COLUMN place_city text NOT NULL DEFAULT '';
ALTER TABLE appointments ADD COLUMN place_postcode text NOT NULL DEFAULT '';

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON technician_shifts
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON technician_areas
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
