SET LOCAL lock_timeout = '5s';
-- The compensating deactivations this service queued for activations that completed after their
-- service order gave up on them (docs: services/service-ordering/docs/ARCHITECTURE.md, "Completion").
-- One row per deactivation, keyed by the externalId this service issued for it, so only an id found
-- here is a compensation, and a compensation that Service Activation never answers can be found
-- (state requested, old updated_at) and asked again, a bounded number of times.
-- Expand-only: a new table, nothing existing changes.
CREATE TABLE activation_compensations (
    -- The idempotency key of the cmd.service.deactivation.create (domain.CompensationExternalID).
    external_id            text PRIMARY KEY,
    -- The activation whose configuration it takes down.
    activation_external_id text NOT NULL UNIQUE REFERENCES activation_requests (external_id),
    service_order_id       uuid NOT NULL REFERENCES service_orders (id),
    item_id                text NOT NULL,
    -- requested: waiting for the result; completed: taken down; failed: Service Activation refused
    -- (the configuration stays on the network, an alert was raised); abandoned: no result after
    -- the last attempt (an alert was raised).
    state                  text NOT NULL
        CONSTRAINT activation_compensations_state_check CHECK (state IN ('requested', 'completed', 'failed', 'abandoned')),
    -- How many times the command was sent, the first included.
    attempts               integer NOT NULL DEFAULT 1,
    reason                 text NOT NULL DEFAULT '',
    created_at             timestamptz NOT NULL DEFAULT now(),
    -- The last send while requested, the last change otherwise.
    updated_at             timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX activation_compensations_requested_idx ON activation_compensations (updated_at) WHERE state = 'requested';

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON activation_compensations
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
