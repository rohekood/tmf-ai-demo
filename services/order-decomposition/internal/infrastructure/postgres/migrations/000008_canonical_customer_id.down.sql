SET LOCAL lock_timeout = '5s';

-- NO-OP FOR THE DATA, deliberately (MIGRATIONS.md s.4): the up migration rewrote the ids to the canonical
-- form; the original forms are not kept, so there is nothing to restore (rollback means restore from the
-- backup taken before the deploy). The canonical ids are valid for the previous release of the code.
-- Only the safety-net triggers and the functions are dropped, so a developer's database can walk down
-- and up again.
DROP TRIGGER IF EXISTS a_canonical_customer_id ON outbox_events;
DROP TRIGGER IF EXISTS a_canonical_customer_id ON decompositions;
DROP FUNCTION IF EXISTS canonicalise_outbox_customer_id();
DROP FUNCTION IF EXISTS canonicalise_decomposition_customer_id();
DROP FUNCTION IF EXISTS canonical_actor_headers(jsonb);
DROP FUNCTION IF EXISTS canonical_customer_json(jsonb, text[]);
DROP FUNCTION IF EXISTS canonical_actor_id(text);
DROP FUNCTION IF EXISTS canonical_customer_id(text);
