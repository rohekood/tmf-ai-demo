SET LOCAL lock_timeout = '5s';
-- When a sender claimed a message (state inProgress) before calling the channel: the claim is
-- committed first, so a crash between the send and the mark leaves an inProgress row that nothing
-- sends again (at most once). NULL outside the claim. Additive: the previous image ignores the column
-- and treats a state other than initial as not to be sent, so it also never sends a claimed message.
ALTER TABLE communication_messages ADD COLUMN claimed_at timestamptz;
