-- TMF671 Promotion and the part of PromotionPattern and PromotionAction the owner-agreed subset
-- supports (docs/design/05_promotion_campaign_flow.md section 4). Campaigns are catalogue data with
-- no customer: no table holds personal data.
CREATE TABLE promotions (
    id               text PRIMARY KEY,
    name             text NOT NULL,
    description      text NOT NULL DEFAULT '',
    promotion_type   text NOT NULL
        CONSTRAINT promotions_type_check CHECK (promotion_type = 'Discount'),
    lifecycle_status text NOT NULL
        CONSTRAINT promotions_status_check
        CHECK (lifecycle_status IN ('draft', 'test', 'waitForApproval', 'release', 'suspend', 'retirement')),
    -- startDateTime is inclusive, endDateTime exclusive; NULL is an open bound.
    valid_for_start  timestamptz,
    valid_for_end    timestamptz,
    -- The resource's lastUpdate; also the timestamp of the campaign events, so microsecond precision.
    last_update      timestamptz NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT promotions_valid_for_check
        CHECK (valid_for_start IS NULL OR valid_for_end IS NULL OR valid_for_end > valid_for_start)
);

-- The lifecycle filter of the list and the startup republish of the release promotions.
CREATE INDEX promotions_lifecycle_status_idx ON promotions (lifecycle_status, created_at, id);

-- PromotionPattern: the subset has exactly one per promotion; the position keeps the shape of
-- TMF671 (a list) so more can be added later without a new resource.
CREATE TABLE promotion_patterns (
    promotion_id text NOT NULL REFERENCES promotions (id) ON DELETE CASCADE,
    position     integer NOT NULL,
    name         text NOT NULL DEFAULT '',
    description  text NOT NULL DEFAULT '',
    -- Accepted and stored, never used: campaigns add up, there is no precedence.
    priority     integer,
    PRIMARY KEY (promotion_id, position)
);

-- PromotionAction. actionType is 'percentage' for now (a TMF extension of the open string);
-- actionValue keeps the decimal string the client sent. offering_id is the actionEntityRef id,
-- NULL for an action that applies to every offering.
CREATE TABLE promotion_actions (
    promotion_id     text NOT NULL,
    pattern_position integer NOT NULL,
    position         integer NOT NULL,
    action_type      text NOT NULL
        CONSTRAINT promotion_actions_type_check CHECK (action_type = 'percentage'),
    action_value     text NOT NULL,
    offering_id      text,
    PRIMARY KEY (promotion_id, pattern_position, position),
    FOREIGN KEY (promotion_id, pattern_position) REFERENCES promotion_patterns (promotion_id, position) ON DELETE CASCADE
);
