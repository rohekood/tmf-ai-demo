-- pending_carts holds the latest version of each cart Pricing could not price because a replica
-- row (the customer's tier, an offering's price) was missing, so the cart is priced when the row
-- arrives instead of waiting for its next change. One row per cart; deleted once priced.
CREATE TABLE pending_carts (
    cart_id UUID PRIMARY KEY,
    customer_id UUID NOT NULL,
    version INTEGER NOT NULL,
    -- the cart's items: [{"id", "offeringId", "quantity"}]
    items JSONB NOT NULL,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX idx_pending_carts_customer ON pending_carts(customer_id);

CREATE TRIGGER audit_trigger_pending_carts AFTER INSERT OR UPDATE OR DELETE ON pending_carts FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
