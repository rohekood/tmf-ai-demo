package rabbitmq

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"testing"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type customerStatusContract struct {
	Statuses []struct {
		Status              string `json:"status"`
		BlocksPartyDeletion bool   `json:"blocksPartyDeletion"`
	} `json:"statuses"`
	UnlistedBlocks bool `json:"unlistedStatusBlocksPartyDeletion"`
}

func loadCustomerStatusContract(t *testing.T) customerStatusContract {
	t.Helper()
	raw, err := os.ReadFile("../../../../../testdata/customer-status/statuses.json")
	require.NoError(t, err)
	var c customerStatusContract
	require.NoError(t, json.Unmarshal(raw, &c))
	require.NotEmpty(t, c.Statuses)
	return c
}

// The saga must agree with party-management's pre-check on which customer statuses block a party
// deletion; both read testdata/customer-status/statuses.json.
func TestHandlePartyDeletionInitiated_MatchesCustomerStatusContract(t *testing.T) {
	contract := loadCustomerStatusContract(t)
	check := func(t *testing.T, status string, blocks bool) {
		h, repo, pub, _ := newFlowHandlers()
		repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{{ID: "c", Status: domain.CustomerStatus(status)}}, nil)
		want := CmdPartyFinalizeDeletion
		if blocks {
			want = CmdPartyCancelDeletion
		}
		pub.On("Publish", mock.Anything, "tmf.party", want, map[string]string{"id": "p-1"}).Return(nil).Once()
		require.NoError(t, h.handlePartyDeletionInitiated(context.Background(), PartyEventPayload{ID: "p-1"}))
		pub.AssertExpectations(t)
	}
	for _, s := range contract.Statuses {
		t.Run(s.Status, func(t *testing.T) { check(t, s.Status, s.BlocksPartyDeletion) })
	}
	t.Run("unlisted", func(t *testing.T) { check(t, "NotAStatus", contract.UnlistedBlocks) })
}

// Every domain.CustomerStatus constant must be listed in the contract and vice versa, so a new
// status cannot be added to customer-management without deciding (in the contract, which the
// party-management pre-check also reads) whether it blocks a party deletion.
func TestCustomerStatusContract_ListsEveryDomainStatus(t *testing.T) {
	contract := loadCustomerStatusContract(t)
	var listed []string
	for _, s := range contract.Statuses {
		listed = append(listed, s.Status)
	}

	file, err := parser.ParseFile(token.NewFileSet(), "../../domain/customer.go", nil, 0)
	require.NoError(t, err)
	var defined []string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			id, ok := vs.Type.(*ast.Ident)
			if !ok || id.Name != "CustomerStatus" {
				continue
			}
			lit := vs.Values[0].(*ast.BasicLit)
			v, err := strconv.Unquote(lit.Value)
			require.NoError(t, err)
			defined = append(defined, v)
		}
	}
	require.NotEmpty(t, defined)
	sort.Strings(listed)
	sort.Strings(defined)
	assert.Equal(t, defined, listed)
}
