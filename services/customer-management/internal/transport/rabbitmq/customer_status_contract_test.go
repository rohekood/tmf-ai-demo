package rabbitmq

import (
	"context"
	"encoding/json"
	"fmt"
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

	src, err := os.ReadFile("../../domain/customer.go")
	require.NoError(t, err)
	defined, err := customerStatusConstValues(src)
	require.NoError(t, err)
	require.NotEmpty(t, defined)
	sort.Strings(listed)
	sort.Strings(defined)
	assert.Equal(t, defined, listed)
}

// customerStatusConstValues returns the string values of every CustomerStatus-typed const in src,
// failing with a descriptive error for a spec whose value is implicit or not a string literal.
func customerStatusConstValues(src []byte) ([]string, error) {
	file, err := parser.ParseFile(token.NewFileSet(), "customer.go", src, 0)
	if err != nil {
		return nil, err
	}
	var defined []string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			id, ok := vs.Type.(*ast.Ident)
			if !ok || id.Name != "CustomerStatus" {
				continue
			}
			if len(vs.Values) != 1 {
				return nil, fmt.Errorf("CustomerStatus const %v needs exactly one explicit string literal value", vs.Names)
			}
			lit, ok := vs.Values[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return nil, fmt.Errorf("CustomerStatus const %v must be a string literal", vs.Names)
			}
			v, err := strconv.Unquote(lit.Value)
			if err != nil {
				return nil, err
			}
			defined = append(defined, v)
		}
	}
	return defined, nil
}

func TestCustomerStatusConstValues_RejectsUnscannableSpecs(t *testing.T) {
	const head = "package domain\ntype CustomerStatus string\n"
	got, err := customerStatusConstValues([]byte(head + "const A CustomerStatus = \"a\"\nconst B string = \"b\"\nvar V CustomerStatus\nconst C = 1\n"))
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, got)

	_, err = customerStatusConstValues([]byte(head + "const (\nA CustomerStatus = \"a\"\nB CustomerStatus\n)\n"))
	assert.ErrorContains(t, err, "exactly one explicit")
	_, err = customerStatusConstValues([]byte(head + "const A CustomerStatus = 1\n"))
	assert.ErrorContains(t, err, "string literal")
	_, err = customerStatusConstValues([]byte(head + "const X = \"x\"\nconst A CustomerStatus = X\n"))
	assert.ErrorContains(t, err, "string literal")
	// A multi-name spec is rejected (two names, two values): pins the != 1 guard against < 1.
	_, err = customerStatusConstValues([]byte(head + "const A, B CustomerStatus = \"a\", \"b\"\n"))
	assert.ErrorContains(t, err, "exactly one explicit")
	_, err = customerStatusConstValues([]byte("package"))
	assert.Error(t, err)
}
