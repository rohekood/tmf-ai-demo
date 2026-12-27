-- The resource an order item holds is what the network inventory reserved for it, and the order
-- keeps it (docs/interfaces/external/network-inventory.md): until now the order read it from the
-- service's own pool_items through pool_item_id, which an external inventory of record does not
-- fill. pool_item_id stays, as the stand-in inventory's own link to its pool row.
ALTER TABLE resource_order_items
    ADD COLUMN resource_ref   text,
    ADD COLUMN resource_value text,
    ADD CONSTRAINT resource_order_items_resource_check CHECK ((resource_ref IS NULL) = (resource_value IS NULL));

-- Backfill: the items that hold, or held, a pool resource keep showing the same one.
UPDATE resource_order_items i SET resource_ref = p.id::text, resource_value = p.value
    FROM pool_items p WHERE p.id = i.pool_item_id;
