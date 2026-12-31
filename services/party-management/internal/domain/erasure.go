package domain

import "errors"

var (
	// ErrPartyErased is the answer to a write that would recreate or change a party that has been
	// erased (docs/architecture/PERSONAL_DATA.md 4.5): nobody can answer it any more.
	ErrPartyErased = errors.New("the party has been erased")
	// ErrNotErasable is the answer to an erase of a party whose status is not one the caller may
	// erase (for example a party that went back to Active): the erase is irreversible, so the status is
	// checked again under the lock of the erase.
	ErrNotErasable = errors.New("party is not in a status that may be erased")
)

// ErasureResult is what one erase of a person did.
type ErasureResult struct {
	// Found is false for a rerun: the party is gone already and the erase only confirmed again.
	Found bool
	// Counts are the rows deleted, anonymised or redacted per table, as the confirmation reports them.
	Counts map[string]int64
}
