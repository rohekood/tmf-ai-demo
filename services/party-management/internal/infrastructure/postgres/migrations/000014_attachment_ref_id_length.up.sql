-- ref_id holds an attachment url for refType S3, and urls are accepted up to 2048 characters
-- (domain.MaxAttachmentURLLength). Widening a VARCHAR is a metadata-only change in PostgreSQL.
ALTER TABLE party_attachments ALTER COLUMN ref_id TYPE VARCHAR(2048);
