-- The link from a TMF620 product offering to the service specification that is its service
-- (docs/ANALYSIS_BROADBAND.md s.5.2): order decomposition replicates it, so the rules live in the
-- catalog and not in the code. offering_id is the primary key: an offering has one service.
CREATE TABLE service_specification_offerings (
    offering_id text PRIMARY KEY,
    spec_id     text NOT NULL REFERENCES service_specifications (id) ON DELETE CASCADE,
    position    integer NOT NULL,
    CONSTRAINT service_spec_offerings_position UNIQUE (spec_id, position)
);

-- Deleting a specification looks for its links (the cascade).
CREATE INDEX service_spec_offerings_spec_idx ON service_specification_offerings (spec_id);

-- Seed: the Fiber 1G bundle and its connectivity part are delivered by CFS_HSI.
INSERT INTO service_specification_offerings (offering_id, spec_id, position)
VALUES ('PO_FIBER_1G_BUNDLE', 'CFS_HSI', 0), ('PO_FIBER_SERVICE', 'CFS_HSI', 1)
ON CONFLICT DO NOTHING;

-- The matrix of docs/ANALYSIS_BROADBAND.md s.5.2 sets ProfileID, QoS and SiteID on CFS_HSI; the
-- seed (000002) declared ProfileID and VlanID only. Idempotent: a name already there is kept. Like
-- the seed it is not audited (the trigger is off for the statement).
ALTER TABLE service_specifications DISABLE TRIGGER audit_trigger;
UPDATE service_specifications
SET characteristics = characteristics || (
    SELECT COALESCE(jsonb_agg(c), '[]'::jsonb) FROM jsonb_array_elements(
        '[{"name":"QoS","description":"Quality of service class: BE","valueType":"string","configurable":true},
          {"name":"SiteID","description":"Installation site","valueType":"string","configurable":true}]'::jsonb) c
    WHERE NOT EXISTS (SELECT 1 FROM jsonb_array_elements(characteristics) e WHERE e->>'name' = c->>'name'))
WHERE id = 'CFS_HSI';
ALTER TABLE service_specifications ENABLE TRIGGER audit_trigger;

-- Audited from here on; the seed above is not (as in 000002).
CREATE TRIGGER audit_trigger
    AFTER INSERT OR UPDATE OR DELETE ON service_specification_offerings
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
