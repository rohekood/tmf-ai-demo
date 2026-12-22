-- GAP-012: user bearer tokens must not sit at rest in outbox_events. Earlier versions copied the
-- caller's Authorization header into each row's headers; strip it from every existing row
-- (PENDING, FAILED, DEAD and PUBLISHED alike). The identity ("user") stays.
UPDATE outbox_events
SET headers = headers - 'Authorization' - 'authorization'
WHERE headers ->> 'Authorization' IS NOT NULL
   OR headers ->> 'authorization' IS NOT NULL;
