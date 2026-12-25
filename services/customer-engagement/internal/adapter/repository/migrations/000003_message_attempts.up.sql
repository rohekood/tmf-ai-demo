-- Failed channel sends of a message; at the ceiling (domain.MaxSendAttempts) its state becomes failed.
ALTER TABLE communication_messages ADD COLUMN attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0);
