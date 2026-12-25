-- addresses is the address register: every address a validation accepted, once. The id is a
-- random UUID that carries nothing of the address (it is the only handle the API hands out).
-- fingerprint is the SHA-256 of the normalized fields (domain.Address.Key), unique, so one
-- address has one row however many times, and from however many replicas, it is validated; the
-- index is on the hash because five 200-character fields do not fit a btree entry.
CREATE TABLE addresses (
    id UUID PRIMARY KEY,
    fingerprint CHAR(64) NOT NULL,
    street VARCHAR(200) NOT NULL,
    number VARCHAR(200) NOT NULL DEFAULT '',
    city VARCHAR(200) NOT NULL,
    zip VARCHAR(10) NOT NULL DEFAULT '',
    country VARCHAR(200) NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idx_addresses_fingerprint UNIQUE (fingerprint)
);
