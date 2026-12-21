-- saga_aliases.saga_id references saga_instances(id) on a fresh database
-- (000003 CREATE TABLE), but a table created by the former gorm AutoMigrate has
-- no foreign key (the model declares none) and 000003 skips it with IF NOT
-- EXISTS. Bring adopted databases to the same schema, idempotently.
--
-- An alias whose saga no longer exists is already dead: GetByAlias resolves it
-- to "not found". Such orphans are deleted, otherwise the constraint could not
-- be added; the count is reported as a NOTICE.
DO $$
DECLARE
    orphans bigint;
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE contype = 'f'
          AND conrelid = 'saga_aliases'::regclass
          AND confrelid = 'saga_instances'::regclass
    ) THEN
        DELETE FROM saga_aliases a
        WHERE NOT EXISTS (SELECT 1 FROM saga_instances s WHERE s.id = a.saga_id);
        GET DIAGNOSTICS orphans = ROW_COUNT;
        IF orphans > 0 THEN
            RAISE NOTICE 'deleted % orphan saga_aliases rows (saga no longer exists)', orphans;
        END IF;

        ALTER TABLE saga_aliases
            ADD CONSTRAINT saga_aliases_saga_id_fkey
            FOREIGN KEY (saga_id) REFERENCES saga_instances (id);
    END IF;
END $$;
