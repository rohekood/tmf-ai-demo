-- A validation can be partial (TMF673): the address is well-formed but lacks what the gazetteer
-- needs to place it. missing names the lacking fields, alternatives holds the candidates the
-- client asked for (addresses, so personal data like the submitted one; they have no register id,
-- none is issued until the client submits the one it picks). A partial validation has no
-- address_id, so the success/address_id constraint stays as it is.
ALTER TABLE address_validations DROP CONSTRAINT chk_address_validations_result;
ALTER TABLE address_validations ADD CONSTRAINT chk_address_validations_result CHECK (result IN ('success', 'partial', 'fail'));
ALTER TABLE address_validations ADD COLUMN missing JSONB NOT NULL DEFAULT '[]';
ALTER TABLE address_validations ADD COLUMN alternatives JSONB NOT NULL DEFAULT '[]';
