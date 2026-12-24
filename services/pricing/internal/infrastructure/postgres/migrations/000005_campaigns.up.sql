-- campaigns is Pricing's replica of the promotions, fed from evt.campaign.created|updated|deleted
-- (pure EDA: Pricing never calls a promotion service). A campaign is a percentage off the list
-- price of the offerings it covers, valid in a time window; it shows on the priced cart as a
-- named discount. source_updated_at orders the writes like the other replicas; active is false
-- for a tombstone (deleted campaign) that keeps an older event from bringing it back.
CREATE TABLE campaigns (
    id UUID PRIMARY KEY, -- Campaign ID
    name VARCHAR(255) NOT NULL,
    percent DECIMAL(5, 2) NOT NULL,
    -- the offerings covered: ["<offering id>", ...]; an empty array means every offering
    offering_ids JSONB NOT NULL DEFAULT '[]',
    valid_from TIMESTAMPTZ, -- NULL: no start
    valid_to TIMESTAMPTZ, -- NULL: no end
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    source_updated_at TIMESTAMPTZ NOT NULL,
    active BOOLEAN NOT NULL DEFAULT TRUE
);

CREATE TRIGGER audit_trigger_campaigns AFTER INSERT OR UPDATE OR DELETE ON campaigns FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
