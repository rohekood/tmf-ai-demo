-- Retry bookkeeping for the outbox worker: a failed publish is retried with backoff
-- (status FAILED, due once next_attempt_at has passed) until attempts reaches the
-- worker's cap, then the event becomes terminal (status DEAD) and is no longer polled.
ALTER TABLE outbox_events
  ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN next_attempt_at TIMESTAMP WITH TIME ZONE;
