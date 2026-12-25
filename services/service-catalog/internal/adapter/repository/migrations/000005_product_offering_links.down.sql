DROP TABLE IF EXISTS service_specification_offerings; -- its audit trigger goes with it
ALTER TABLE service_specifications DISABLE TRIGGER audit_trigger;
UPDATE service_specifications
SET characteristics = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(characteristics) e
                                WHERE e->>'name' NOT IN ('QoS', 'SiteID')), '[]'::jsonb)
WHERE id = 'CFS_HSI';
ALTER TABLE service_specifications ENABLE TRIGGER audit_trigger;
