-- gazetteer_key is how a city or street name is compared: lower case, surrounding blanks cut,
-- inner runs of whitespace collapsed to one space. The lookup applies it to the submitted name
-- in the same statement, so both sides are normalized by the one definition.
CREATE FUNCTION gazetteer_key(name text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    RETURN lower(regexp_replace(btrim(name), '\s+', ' ', 'g'));

-- gazetteer_ranges is the street-level coverage of the network: the zone and technology offered
-- along a street of a city, either on the whole street (number_from and number_to NULL) or on a
-- range of house numbers (both set, inclusive), optionally only its odd or only its even side
-- (a street's two sides are often served from different cabinets). city and street are the
-- display names; the generated keys are what is looked up. Where ranges overlap the narrowest
-- one wins (then an odd/even one over an 'all' one, then the lowest id), so a house can be
-- carved out of a street. An address no row covers is not in the gazetteer.
CREATE TABLE gazetteer_ranges (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    city VARCHAR(200) NOT NULL,
    street VARCHAR(200) NOT NULL,
    city_key VARCHAR(200) GENERATED ALWAYS AS (gazetteer_key(city)) STORED,
    street_key VARCHAR(200) GENERATED ALWAYS AS (gazetteer_key(street)) STORED,
    number_from INTEGER,
    number_to INTEGER,
    parity VARCHAR(4) NOT NULL DEFAULT 'all',
    zone_id VARCHAR(50) NOT NULL,
    technology VARCHAR(50) NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chk_gazetteer_ranges_parity CHECK (parity IN ('all', 'odd', 'even')),
    CONSTRAINT chk_gazetteer_ranges_numbers CHECK (
        (number_from IS NULL AND number_to IS NULL AND parity = 'all')
        OR (number_from IS NOT NULL AND number_to IS NOT NULL AND number_from >= 0 AND number_from <= number_to)),
    CONSTRAINT chk_gazetteer_ranges_text CHECK (city_key <> '' AND street_key <> '' AND zone_id <> '' AND technology <> '')
);

-- One entry per city, street, side and range; a re-load replaces it (ON CONFLICT on this index).
CREATE UNIQUE INDEX idx_gazetteer_ranges_entry ON gazetteer_ranges
    (city_key, street_key, parity, COALESCE(number_from, -1), COALESCE(number_to, -1));

CREATE TRIGGER audit_trigger_gazetteer_ranges AFTER INSERT OR UPDATE OR DELETE ON gazetteer_ranges FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
