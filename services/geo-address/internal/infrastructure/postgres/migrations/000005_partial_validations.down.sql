DELETE FROM address_validations WHERE result = 'partial';
ALTER TABLE address_validations DROP COLUMN alternatives;
ALTER TABLE address_validations DROP COLUMN missing;
ALTER TABLE address_validations DROP CONSTRAINT chk_address_validations_result;
ALTER TABLE address_validations ADD CONSTRAINT chk_address_validations_result CHECK (result IN ('success', 'fail'));
