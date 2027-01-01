-- LOSSY: every compensation row (the deactivations queued for late activations, with their state, attempts and reason) is dropped, so an open retry or alert is forgotten; the service orders stay. Back up before rolling back past 000009.
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS activation_compensations;
