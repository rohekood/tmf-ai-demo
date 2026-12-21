DROP TABLE IF EXISTS saga_aliases;
DROP INDEX IF EXISTS uq_saga_instances_active_cart;
ALTER TABLE saga_instances ADD CONSTRAINT saga_instances_cart_id_key UNIQUE (cart_id);
