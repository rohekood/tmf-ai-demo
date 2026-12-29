package erasure_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

func TestSealIDRoundTripsAndBindsTheCiphertextToItsRequest(t *testing.T) {
	k := testKeys(t)
	sealed, version, err := k.SealID("req-1", "customer-1")
	require.NoError(t, err)
	assert.Equal(t, k.KeyVersion(), version)
	assert.NotContains(t, sealed, "customer-1")

	ref := k.CustomerRef("customer-1")
	id, err := k.OpenID("req-1", ref, version, sealed)
	require.NoError(t, err)
	assert.Equal(t, "customer-1", id)

	again, _, err := k.SealID("req-1", "customer-1")
	require.NoError(t, err)
	assert.NotEqual(t, sealed, again, "a fresh nonce per seal")

	_, err = k.OpenID("req-2", ref, version, sealed)
	assert.Error(t, err, "bound to the request id")
	_, err = k.OpenID("req-1", k.CustomerRef("customer-2"), version, sealed)
	assert.Error(t, err, "bound to the customer_ref")
	_, err = k.OpenID("req-1", ref, "9", sealed)
	assert.ErrorContains(t, err, "unknown ledger key version")
	_, err = k.OpenID("req-1", ref, version, "not base64!")
	assert.Error(t, err)
}

func TestOpenIDRefusesAnIDThatDoesNotHashToTheRef(t *testing.T) {
	k := testKeys(t)
	// Sealed for customer-1 but presented with customer-2's ref after re-sealing under that ref's AAD:
	// the AEAD already binds the ref, so the hash check is the second line; reach it with a second
	// key set whose ref key differs.
	sealed, version, err := k.SealID("req-1", "customer-1")
	require.NoError(t, err)
	other, err := erasure.LoadKeys(env(map[string]string{erasure.EnvRefKey: strings.Repeat("11", 32), erasure.EnvLedgerKey: ledgerKeyHex}))
	require.NoError(t, err)
	_, err = other.OpenID("req-1", k.CustomerRef("customer-1"), version, sealed)
	assert.ErrorContains(t, err, "not the HMAC")
}

func TestSealIDValidatesItsInputAndNeedsTheLedgerKey(t *testing.T) {
	k := testKeys(t)
	_, _, err := k.SealID("req-1", "  ")
	assert.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
	_, _, err = k.SealID("bad id/", "customer-1")
	assert.ErrorContains(t, err, "request id")

	consumer, err := erasure.LoadConsumerKeys(env(map[string]string{erasure.EnvRefKey: refKeyHex}))
	require.NoError(t, err)
	_, _, err = consumer.SealID("req-1", "customer-1")
	assert.ErrorIs(t, err, erasure.ErrNoLedgerKey)
}
