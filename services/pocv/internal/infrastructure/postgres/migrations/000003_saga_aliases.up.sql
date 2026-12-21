-- A cart may be checked out again once its previous saga is terminal, so the
-- cart id is unique only among non-terminal sagas.
ALTER TABLE saga_instances DROP CONSTRAINT saga_instances_cart_id_key;
CREATE UNIQUE INDEX uq_saga_instances_active_cart
    ON saga_instances (cart_id)
    WHERE status <> 'COMPLETED' AND status <> 'FAILED';

-- A repeated checkout on a cart with a running saga is folded into it: the id
-- already handed to that caller resolves to the running saga.
CREATE TABLE saga_aliases (
    alias_id UUID PRIMARY KEY,
    saga_id UUID NOT NULL REFERENCES saga_instances (id)
);

CREATE INDEX idx_saga_aliases_saga_id ON saga_aliases (saga_id);
