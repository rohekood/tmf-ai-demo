-- Irreversible by policy (see the down-migration policy in
-- services/pocv/docs/ARCHITECTURE.md): the up migration allows several saga
-- rows per cart (terminal plus active), so UNIQUE (cart_id) cannot be restored
-- without deleting sagas, and dropping saga_aliases would lose the ids already
-- handed to callers. Restore from a backup instead.
DO $$
BEGIN
    RAISE EXCEPTION 'migration 000003 is irreversible: per-cart uniqueness cannot be restored and saga_aliases would be lost';
END $$;
