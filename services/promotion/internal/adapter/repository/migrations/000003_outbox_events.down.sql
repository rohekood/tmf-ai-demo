-- LOSSY: unpublished campaign events in outbox_events are lost; rolling back past this version needs a backup first.
DROP TABLE IF EXISTS outbox_events;
