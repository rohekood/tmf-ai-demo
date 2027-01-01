-- LOSSY: every promotion, pattern and action is dropped; rolling back past this version needs a backup first.
DROP TABLE IF EXISTS promotion_actions;
DROP TABLE IF EXISTS promotion_patterns;
DROP TABLE IF EXISTS promotions;
