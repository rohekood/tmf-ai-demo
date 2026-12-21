-- The repository models (time.Time) map to timestamptz, which is what the
-- former gorm AutoMigrate created. Convert the columns 000001 created as plain
-- timestamp; existing values were written in UTC. A no-op on columns that are
-- already timestamptz (databases adopted from AutoMigrate).
DO $$
DECLARE
    c record;
BEGIN
    FOR c IN
        SELECT table_name, column_name
        FROM information_schema.columns
        WHERE table_schema = current_schema()
          AND table_name IN ('saga_instances', 'outbox_events')
          AND column_name IN ('created_at', 'updated_at', 'processed_at')
          AND data_type = 'timestamp without time zone'
    LOOP
        EXECUTE format('ALTER TABLE %I ALTER COLUMN %I TYPE timestamptz USING %I AT TIME ZONE ''UTC''',
                       c.table_name, c.column_name, c.column_name);
    END LOOP;
END $$;
