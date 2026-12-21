-- Scope attachment bytes to the party that owns them, so a content id supplied by a client can
-- never be read or overwritten through another party.
ALTER TABLE attachment_contents ADD COLUMN IF NOT EXISTS party_id VARCHAR(255);

-- Backfill: the repository always stores the bytes under the attachment's own id.
UPDATE attachment_contents ac
   SET party_id = pa.owner_id
  FROM party_attachments pa
 WHERE pa.id = ac.id AND pa.ref_type = 'Internal' AND ac.party_id IS NULL;

-- Rows no live attachment owns are unreachable orphans (and the content an exploit could target).
DELETE FROM attachment_contents WHERE party_id IS NULL;

ALTER TABLE attachment_contents ALTER COLUMN party_id SET NOT NULL;
ALTER TABLE attachment_contents
    ADD CONSTRAINT fk_attachment_contents_party
    FOREIGN KEY (party_id) REFERENCES parties(id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS idx_attachment_contents_party ON attachment_contents (party_id);
