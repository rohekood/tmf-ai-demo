-- TMF673 carries provideAlternative on the GeographicAddressValidation resource: the stored
-- validation echoes the request flag. Validations stored before this column asked for none.
ALTER TABLE address_validations ADD COLUMN provide_alternative BOOLEAN NOT NULL DEFAULT false;
