DROP INDEX IF EXISTS idx_attachment_contents_party;
ALTER TABLE attachment_contents DROP CONSTRAINT IF EXISTS fk_attachment_contents_party;
ALTER TABLE attachment_contents DROP COLUMN IF EXISTS party_id;
