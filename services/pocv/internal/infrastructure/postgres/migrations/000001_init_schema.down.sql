-- Irreversible by policy (see the down-migration policy in
-- services/pocv/docs/ARCHITECTURE.md): dropping the tables would destroy every
-- saga and outbox row. Restore from a backup instead.
DO $$
BEGIN
    RAISE EXCEPTION 'migration 000001 is irreversible: it would drop saga_instances and outbox_events with all their data';
END $$;
