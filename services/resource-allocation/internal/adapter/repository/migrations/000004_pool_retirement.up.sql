-- Pool administration: a resource can be retired (a failed port, a recalled ONT, a VLAN id taken
-- back by the network team). A retired resource is never handed out again; the row stays, because
-- order items name it as history and the audit trail keeps who retired it.
ALTER TABLE pool_items ADD COLUMN retired_at timestamptz;

-- Allocation reads the first free resource of a specification: a retired one is not free.
DROP INDEX pool_items_free_idx;
CREATE INDEX pool_items_free_idx ON pool_items (resource_specification_id, seq)
    WHERE allocated_item_id IS NULL AND retired_at IS NULL;
