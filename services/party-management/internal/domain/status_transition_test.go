package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/party-management/internal/domain"
)

const (
	ind = domain.PartyTypeIndividual
	org = domain.PartyTypeOrganization
)

func TestCheckStatusTransition(t *testing.T) {
	cases := []struct {
		name     string
		typ      domain.PartyType
		from, to string
		want     error
		stored   string // status to store when want is nil
	}{
		{"no status sent", ind, "Active", "", nil, "Active"},
		{"unchanged active", ind, "Active", "Active", nil, "Active"},
		{"unchanged pending", ind, "DeletionPending", "DeletionPending", nil, "DeletionPending"},
		{"unchanged deleted", org, "Deleted", "Deleted", nil, "Deleted"},
		{"initialized to active", ind, "Initialized", "Active", nil, "Active"},
		{"active to validated", org, "Active", "Validated", nil, "Validated"},
		{"active to initialized", ind, "Active", "Initialized", nil, "Initialized"},
		{"unknown stored status to active", ind, "Legacy", "Active", nil, "Active"},
		{"unchanged unknown stored status", ind, "Legacy", "Legacy", nil, "Legacy"},
		// TMF632 values, per party type, in the TMF spelling (lower case) and the stored one.
		{"tmf lower case initialized", ind, "Active", "initialized", nil, "Initialized"},
		{"tmf lower case validated", org, "Initialized", "validated", nil, "Validated"},
		{"tmf deceased individual", ind, "Validated", "deceased", nil, "Deceased"},
		{"stored case deceased individual", ind, "Validated", "Deceased", nil, "Deceased"},
		{"tmf closed organization", org, "Validated", "closed", nil, "Closed"},
		{"stored case closed organization", org, "Validated", "Closed", nil, "Closed"},
		{"lower case repeats stored status", ind, "Deceased", "deceased", nil, "Deceased"},
		{"lower case project extension", ind, "Initialized", "active", nil, "Active"},
		// deceased and closed are not terminal: TMF632 defines the values, no transition rule.
		{"leave deceased", ind, "Deceased", "validated", nil, "Validated"},
		{"leave closed", org, "Closed", "Active", nil, "Active"},
		// a value of the other party type is invalid
		{"deceased organization", org, "Validated", "deceased", domain.ErrInvalidStatus, ""},
		{"Deceased organization", org, "Validated", "Deceased", domain.ErrInvalidStatus, ""},
		{"closed individual", ind, "Validated", "closed", domain.ErrInvalidStatus, ""},
		{"Closed individual", ind, "Validated", "Closed", domain.ErrInvalidStatus, ""},
		// erasure statuses stay guarded, in any spelling
		{"active to pending", ind, "Active", "DeletionPending", domain.ErrStatusTransition, ""},
		{"active to pending lower", ind, "Active", "deletionpending", domain.ErrStatusTransition, ""},
		{"initialized to deleted", org, "Initialized", "Deleted", domain.ErrStatusTransition, ""},
		{"pending to active", ind, "DeletionPending", "Active", domain.ErrStatusTransition, ""},
		{"pending to deleted", ind, "DeletionPending", "Deleted", domain.ErrStatusTransition, ""},
		{"deleted to active", org, "Deleted", "active", domain.ErrStatusTransition, ""},
		{"deleted to pending", ind, "Deleted", "DeletionPending", domain.ErrStatusTransition, ""},
		{"deleted to deceased", ind, "Deleted", "deceased", domain.ErrStatusTransition, ""},
		{"unknown value", ind, "Active", "Suspended", domain.ErrInvalidStatus, ""},
		{"unknown value on a deleted party", ind, "Deleted", "Bogus", domain.ErrInvalidStatus, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := domain.CheckStatusTransition(c.typ, c.from, c.to)
			if c.want == nil {
				require.NoError(t, err)
				assert.Equal(t, c.stored, got)
				return
			}
			assert.ErrorIs(t, err, c.want)
		})
	}
}

func TestCanonicalStatus(t *testing.T) {
	cases := map[string]string{
		"deceased": "Deceased", "Deceased": "Deceased", "DECEASED": "Deceased",
		"closed": "Closed", "initialized": "Initialized", "validated": "Validated",
		"active": "Active", "deletionpending": "DeletionPending", "deleted": "Deleted",
		"bogus": "bogus", "": "",
	}
	for in, want := range cases {
		assert.Equal(t, want, domain.CanonicalStatus(in), in)
	}
}
