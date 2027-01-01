package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/party-management/internal/domain"
)

func TestCheckStatusTransition(t *testing.T) {
	cases := []struct {
		name     string
		from, to string
		want     error
	}{
		{"no status sent", "Active", "", nil},
		{"unchanged active", "Active", "Active", nil},
		{"unchanged pending", "DeletionPending", "DeletionPending", nil},
		{"unchanged deleted", "Deleted", "Deleted", nil},
		{"initialized to active", "Initialized", "Active", nil},
		{"active to validated", "Active", "Validated", nil},
		{"active to initialized", "Active", "Initialized", nil},
		{"unknown stored status to active", "Legacy", "Active", nil},
		{"active to pending", "Active", "DeletionPending", domain.ErrStatusTransition},
		{"initialized to deleted", "Initialized", "Deleted", domain.ErrStatusTransition},
		{"pending to active", "DeletionPending", "Active", domain.ErrStatusTransition},
		{"pending to deleted", "DeletionPending", "Deleted", domain.ErrStatusTransition},
		{"deleted to active", "Deleted", "Active", domain.ErrStatusTransition},
		{"deleted to pending", "Deleted", "DeletionPending", domain.ErrStatusTransition},
		{"unknown value", "Active", "Suspended", domain.ErrInvalidStatus},
		{"lower case value", "Active", "active", domain.ErrInvalidStatus},
		{"unknown value on a deleted party", "Deleted", "Bogus", domain.ErrInvalidStatus},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := domain.CheckStatusTransition(c.from, c.to)
			if c.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, c.want)
		})
	}
}
