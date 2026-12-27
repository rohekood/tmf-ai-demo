-- Field technicians, the TMF646 appointments booked on them and the TMF697 work order each
-- appointment creates.
CREATE TABLE technicians (
    id   text PRIMARY KEY,
    name text NOT NULL
);

-- The technicians are the roster of the field workforce system (WFM). This table is the stand-in
-- WFM's roster (docs/interfaces/external/wfm.md): schema only, no seed. Migrations used to insert
-- TECH-001 and TECH-002 here; databases that ran them keep those rows. A fixture crew is loaded by
-- the stand-in when APPOINTMENT_STANDIN_SEED_CREW=true, or created through the technician API.

CREATE TABLE appointments (
    id            uuid PRIMARY KEY,
    technician_id text NOT NULL REFERENCES technicians (id),
    slot_start    timestamptz NOT NULL,
    slot_end      timestamptz NOT NULL,
    status        text NOT NULL
        CONSTRAINT appointments_status_check CHECK (status IN ('confirmed', 'completed')),
    -- Opaque ids only (customer, product order, geographic address): no name, no street.
    customer_id   text NOT NULL DEFAULT '',
    order_id      text NOT NULL DEFAULT '',
    place_id      text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT appointments_slot_check CHECK (slot_end > slot_start),
    -- The double-booking guard: a technician holds one appointment per slot, whatever the number
    -- of replicas or concurrent requests; the loser of a race gets a unique violation.
    CONSTRAINT appointments_technician_slot_key UNIQUE (technician_id, slot_start)
);

-- Slot search reads the booked slots of a time range.
CREATE INDEX appointments_slot_start_idx ON appointments (slot_start);
CREATE INDEX appointments_order_idx ON appointments (order_id) WHERE order_id <> '';

CREATE TABLE work_orders (
    id             uuid PRIMARY KEY,
    appointment_id uuid NOT NULL UNIQUE REFERENCES appointments (id),
    technician_id  text NOT NULL REFERENCES technicians (id),
    work_type      text NOT NULL DEFAULT 'installation',
    state          text NOT NULL
        CONSTRAINT work_orders_state_check CHECK (state IN ('acknowledged', 'inProgress', 'completed')),
    scheduled_start timestamptz NOT NULL,
    scheduled_end   timestamptz NOT NULL,
    order_id       text NOT NULL DEFAULT '',
    completed_at   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX work_orders_state_idx ON work_orders (state);
