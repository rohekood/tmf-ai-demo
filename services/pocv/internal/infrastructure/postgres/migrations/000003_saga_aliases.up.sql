-- A cart may be checked out again once its previous saga is terminal, so the
-- cart id is unique only among non-terminal sagas. Both names are dropped:
-- migration 000001 and the former gorm AutoMigrate named the constraint
-- differently. Idempotent so databases created by AutoMigrate can adopt it.
ALTER TABLE saga_instances DROP CONSTRAINT IF EXISTS saga_instances_cart_id_key;
ALTER TABLE saga_instances DROP CONSTRAINT IF EXISTS uni_saga_instances_cart_id;
CREATE UNIQUE INDEX IF NOT EXISTS uq_saga_instances_active_cart
    ON saga_instances (cart_id)
    WHERE status <> 'COMPLETED' AND status <> 'FAILED';

-- A repeated checkout on a cart with a running saga is folded into it: the id
-- already handed to that caller resolves to the running saga.
CREATE TABLE IF NOT EXISTS saga_aliases (
    alias_id UUID PRIMARY KEY,
    saga_id UUID NOT NULL REFERENCES saga_instances (id)
);

CREATE INDEX IF NOT EXISTS idx_saga_aliases_saga_id ON saga_aliases (saga_id);
