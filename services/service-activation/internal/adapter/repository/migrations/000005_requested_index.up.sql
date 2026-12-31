-- The resumer looks for commands still requested after the consumer gave up on them; the partial
-- index keeps that scan small however many finished rows there are.
CREATE INDEX idx_activations_requested ON activations (updated_at) WHERE state = 'requested';
CREATE INDEX idx_deactivations_requested ON deactivations (updated_at) WHERE state = 'requested';
