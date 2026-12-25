-- A table this migration created is dropped with every row in it (the links, seeded or added
-- later): a down of a creating migration reverts the whole feature, and nothing else references
-- the table. QoS and SiteID are removed from CFS_HSI by name: the seed of 000002 never had them.
-- A down that only undoes what its up added is 000006's, whose specification pre-exists its table.
DROP TABLE IF EXISTS service_specification_offerings; -- its audit trigger goes with it
ALTER TABLE service_specifications DISABLE TRIGGER audit_trigger;
UPDATE service_specifications
SET characteristics = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(characteristics) e
                                WHERE e->>'name' NOT IN ('QoS', 'SiteID')), '[]'::jsonb)
WHERE id = 'CFS_HSI';
ALTER TABLE service_specifications ENABLE TRIGGER audit_trigger;
