-- Fails (rather than truncating) when a row longer than 255 characters exists.
ALTER TABLE party_attachments ALTER COLUMN ref_id TYPE VARCHAR(255);
