-- address_validations stores every GeographicAddressValidation the API answered (TMF673), so it
-- has an href and a GET. The submitted address is kept as normalized and is personal data, like
-- the register's. address_id is the register id of a valid address; it is deliberately not a
-- foreign key, so expiring register rows (gap-025-geo-address-register-retention) never has to
-- touch the validations. Text columns, not varchar(200): an address that fails validation for
-- being too long is stored too.
CREATE TABLE address_validations (
    id UUID PRIMARY KEY,
    state VARCHAR(30) NOT NULL,
    result VARCHAR(10) NOT NULL,
    validation_date TIMESTAMPTZ NOT NULL,
    street TEXT NOT NULL,
    number TEXT NOT NULL DEFAULT '',
    city TEXT NOT NULL,
    zip TEXT NOT NULL DEFAULT '',
    country TEXT NOT NULL DEFAULT '',
    failures JSONB NOT NULL DEFAULT '[]',
    address_id UUID,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chk_address_validations_result CHECK (result IN ('success', 'fail')),
    CONSTRAINT chk_address_validations_address CHECK ((result = 'success') = (address_id IS NOT NULL))
);

-- service_qualification_checks stores every CheckServiceQualification the API answered (TMF645);
-- its items are in service_qualification_items, in request order (position).
CREATE TABLE service_qualification_checks (
    id UUID PRIMARY KEY,
    state VARCHAR(30) NOT NULL,
    effective_date TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX idx_service_qualification_checks_listing ON service_qualification_checks (effective_date DESC, id);

CREATE TABLE service_qualification_items (
    check_id UUID NOT NULL REFERENCES service_qualification_checks (id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    item_id TEXT NOT NULL DEFAULT '',
    specification_id TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL DEFAULT '',
    street TEXT NOT NULL,
    number TEXT NOT NULL DEFAULT '',
    city TEXT NOT NULL,
    zip TEXT NOT NULL DEFAULT '',
    country TEXT NOT NULL DEFAULT '',
    result VARCHAR(12) NOT NULL,
    zone_id TEXT NOT NULL DEFAULT '',
    technology TEXT NOT NULL DEFAULT '',
    reason_code TEXT NOT NULL DEFAULT '',
    reason_label TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (check_id, position),
    CONSTRAINT chk_service_qualification_items_result CHECK (result IN ('qualified', 'unqualified'))
);

CREATE INDEX idx_service_qualification_items_filter ON service_qualification_items (specification_id, result, check_id);

CREATE TRIGGER audit_trigger_address_validations AFTER INSERT OR UPDATE OR DELETE ON address_validations FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
CREATE TRIGGER audit_trigger_service_qualification_checks AFTER INSERT OR UPDATE OR DELETE ON service_qualification_checks FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
CREATE TRIGGER audit_trigger_service_qualification_items AFTER INSERT OR UPDATE OR DELETE ON service_qualification_items FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
