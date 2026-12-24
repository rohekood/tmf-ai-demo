-- TMF633 ServiceSpecification and its serviceSpecRelationship list (a CFS depends on the RFSs
-- that realise it).
CREATE TABLE service_specifications (
    id               text PRIMARY KEY,
    name             text NOT NULL,
    description      text NOT NULL DEFAULT '',
    version          text NOT NULL,
    spec_type        text NOT NULL
        CONSTRAINT service_specifications_type_check
        CHECK (spec_type IN ('CustomerFacingServiceSpecification', 'ResourceFacingServiceSpecification')),
    lifecycle_status text NOT NULL,
    is_bundle        boolean NOT NULL DEFAULT false,
    valid_for_start  timestamptz,
    valid_for_end    timestamptz,
    characteristics  jsonb NOT NULL DEFAULT '[]'::jsonb,
    last_update      timestamptz NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT service_specifications_name_version_key UNIQUE (name, version)
);

CREATE TABLE service_specification_relationships (
    source_id         text NOT NULL REFERENCES service_specifications (id) ON DELETE CASCADE,
    position          integer NOT NULL,
    target_id         text NOT NULL REFERENCES service_specifications (id),
    name              text NOT NULL DEFAULT '',
    relationship_type text NOT NULL,
    role              text NOT NULL DEFAULT '',
    PRIMARY KEY (source_id, position),
    CONSTRAINT service_spec_relationships_unique UNIQUE (source_id, target_id, relationship_type),
    CONSTRAINT service_spec_relationships_not_self CHECK (source_id <> target_id)
);

-- Deleting a specification looks for the ones that still relate to it.
CREATE INDEX service_spec_relationships_target_idx ON service_specification_relationships (target_id);
