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

-- The links that used to be seeded here (PO_FIBER_1G_BUNDLE and PO_FIBER_SERVICE to CFS_HSI) and the
-- QoS and SiteID characteristics this file added to CFS_HSI are no longer written by the migration
-- (task real-seed-out-of-migrations): migrations are schema only. Databases that ran them keep the
-- rows; scripts/seed/seed-reference-data.sh service-specs loads CFS_HSI with all four characteristics,
-- and scripts/seed/seed-catalog.sh links the real offerings.

-- Audited from the start: every link written later, by the API or by a seed, is in the audit log.
CREATE TRIGGER audit_trigger
    AFTER INSERT OR UPDATE OR DELETE ON service_specification_offerings
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
