SET LOCAL lock_timeout = '5s';
-- LOSSY: the queue of external attachment objects still to delete is dropped with its rows; an erased person whose objects were not deleted yet would keep them with nothing left to say so. Rolling back past this version needs a backup first (MIGRATIONS.md s.4).
DROP TABLE IF EXISTS attachment_deletions;
