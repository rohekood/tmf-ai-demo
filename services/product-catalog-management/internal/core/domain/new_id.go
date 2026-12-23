package domain

import "github.com/google/uuid"

// NewID returns the id for a new entity: the given one (derived from the create message's
// correlation id, so a redelivery maps to the same row) or, when empty, a random UUID.
func NewID(given string) string {
	if given != "" {
		return given
	}
	return uuid.New().String()
}
