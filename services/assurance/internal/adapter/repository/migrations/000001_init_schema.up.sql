-- TMF621 trouble tickets: the work item an operator handles when an order fails or is held.
CREATE TABLE trouble_tickets (
    id                uuid PRIMARY KEY,
    name              text NOT NULL,
    description       text NOT NULL DEFAULT '',
    -- TMF621 TroubleTicketSeverityType-like free value (major, minor, ...) and ticketType.
    severity          text NOT NULL,
    ticket_type       text NOT NULL,
    -- Where the ticket came from: a failed service order, a held product order or an operator.
    source            text NOT NULL
        CONSTRAINT trouble_tickets_source_check CHECK (source IN ('serviceOrderFailed', 'orderHeld', 'manual')),
    -- Identifies the event a ticket was opened for ('serviceOrder:<id>', 'order:<id>'): one ticket
    -- per key, so a redelivered event opens nothing new. Empty for a manual ticket.
    source_key        text NOT NULL DEFAULT '',
    status            text NOT NULL
        CONSTRAINT trouble_tickets_status_check CHECK (status IN ('acknowledged', 'inProgress', 'resolved', 'closed', 'cancelled')),
    -- The order the ticket is about (opaque ids, may be empty).
    order_id          text NOT NULL DEFAULT '',
    service_order_id  text NOT NULL DEFAULT '',
    saga_id           text NOT NULL DEFAULT '',
    customer_id       text NOT NULL DEFAULT '',
    status_change_reason text NOT NULL DEFAULT '',
    resolution        text NOT NULL DEFAULT '',
    resolution_code   text NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    resolved_at       timestamptz
);
CREATE UNIQUE INDEX trouble_tickets_source_key_idx ON trouble_tickets (source_key) WHERE source_key <> '';
CREATE INDEX trouble_tickets_created_idx ON trouble_tickets (created_at DESC);
CREATE INDEX trouble_tickets_status_idx ON trouble_tickets (status, created_at DESC);
CREATE INDEX trouble_tickets_order_id_idx ON trouble_tickets (order_id) WHERE order_id <> '';
