-- The up migration rewrites data (and merges rows that differed only in the form of the id); the
-- original forms are not kept, so there is nothing to restore. The canonical ids are valid for the
-- previous release of the code.
SELECT 1;
