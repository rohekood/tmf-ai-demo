SET LOCAL lock_timeout = '5s';

-- The installation visits Order Management recorded (evt.order.management.installation.completed),
-- one per product order, kept whether or not the service order exists yet: a service order that
-- needs an installation (item characteristic InstallationRequired=true) completes only when its
-- activations passed and its product order has a row here (services/service-ordering/docs/
-- ARCHITECTURE.md, "Installation"). Ids and a date only, no personal data.
CREATE TABLE installations (
    order_id      text PRIMARY KEY,
    work_order_id text NOT NULL,
    completed_at  timestamptz NOT NULL,
    recorded_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON installations
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

-- When an order that needs an installation had all its activations completed and started to wait
-- for the visit: what the installation timeout is measured from. Null for every other order; the
-- previous image neither reads nor writes it.
ALTER TABLE service_orders ADD COLUMN installation_wait_since timestamptz;

CREATE INDEX idx_service_orders_awaiting_installation ON service_orders (installation_wait_since)
    WHERE state = 'inProgress' AND installation_wait_since IS NOT NULL;
