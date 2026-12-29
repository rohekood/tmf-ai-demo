package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestErasureRequest_MissingServices(t *testing.T) {
	r := ErasureRequest{
		ExpectedServices: []string{"account-payment", "quote"},
		Confirmations:    map[string]ErasureConfirmation{"quote": {}},
	}
	assert.Equal(t, []string{"account-payment"}, r.MissingServices())

	r.Confirmations["account-payment"] = ErasureConfirmation{}
	assert.Empty(t, r.MissingServices())
	assert.Empty(t, ErasureRequest{}.MissingServices())
}
