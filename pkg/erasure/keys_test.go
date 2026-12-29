package erasure_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

var (
	refKeyHex    = strings.Repeat("ab", 32)
	ledgerKeyHex = strings.Repeat("cd", 32)
	oldKeyHex    = strings.Repeat("ef", 32)
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func testKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	k, err := erasure.LoadKeys(env(map[string]string{erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: ledgerKeyHex}))
	require.NoError(t, err)
	return k
}

// Existing ledgers: a ref written before the canonicalisation was the HMAC of the id as given, and
// ids are generated canonical (uuid.NewString), so the canonical form gives the very same ref.
func TestCustomerRefOfAUUIDIsCanonicalAndBackwardCompatible(t *testing.T) {
	k := testKeys(t)
	raw, _ := hex.DecodeString(refKeyHex)
	legacy := func(id string) string {
		m := hmac.New(sha256.New, raw)
		m.Write([]byte(id))
		return hex.EncodeToString(m.Sum(nil))
	}
	id := uuid.NewString()
	assert.Equal(t, legacy(id), k.CustomerRef(id), "a canonical id: the ref an older service wrote")
	for _, form := range []string{strings.ToUpper(id), "{" + id + "}", "urn:uuid:" + id, strings.ReplaceAll(id, "-", "")} {
		assert.Equal(t, legacy(id), k.CustomerRef(form), form)
	}
	assert.Equal(t, legacy("Customer-1"), k.CustomerRef("Customer-1"), "a non-uuid id is as given, case kept")
	assert.NotEqual(t, k.CustomerRef("customer-1"), k.CustomerRef("Customer-1"))
}

func TestCustomerRefIsTheHexHMACOfTheIDUnderTheRefKey(t *testing.T) {
	k := testKeys(t)
	raw, _ := hex.DecodeString(refKeyHex)
	m := hmac.New(sha256.New, raw)
	m.Write([]byte("customer-1"))
	assert.Equal(t, hex.EncodeToString(m.Sum(nil)), k.CustomerRef("customer-1"))
	assert.Len(t, k.CustomerRef("customer-1"), 64)
	assert.NotEqual(t, k.CustomerRef("customer-1"), k.CustomerRef("customer-2"))
	assert.NotContains(t, k.CustomerRef("customer-1"), "customer-1")

	other, err := erasure.LoadKeys(env(map[string]string{erasure.EnvRefKey: strings.Repeat("11", 32), erasure.EnvLedgerKey: ledgerKeyHex}))
	require.NoError(t, err)
	assert.NotEqual(t, k.CustomerRef("customer-1"), other.CustomerRef("customer-1"), "the ref depends on the key")
}

func TestLoadKeysFailsClosedUnlessTheEnvironmentIsAllowlisted(t *testing.T) {
	for _, appEnv := range []string{"", "   ", "production", "prod", " Production ", "PROD", "staging", "stage", "qa", "devel", "development-like", "tset"} {
		_, err := erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: appEnv}))
		require.ErrorIs(t, err, erasure.ErrKeysMissing, appEnv)
		assert.ErrorContains(t, err, erasure.EnvRefKey)

		_, err = erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: appEnv, erasure.EnvRefKey: refKeyHex}))
		require.ErrorIs(t, err, erasure.ErrKeysMissing)
		assert.ErrorContains(t, err, erasure.EnvLedgerKey)

		_, err = erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: appEnv, erasure.EnvLedgerKey: ledgerKeyHex}))
		require.ErrorIs(t, err, erasure.ErrKeysMissing)
		assert.ErrorContains(t, err, erasure.EnvRefKey)

		k, err := erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: appEnv, erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: ledgerKeyHex}))
		require.NoError(t, err)
		assert.False(t, k.Insecure())
	}
}

func TestIsDevEnvironment(t *testing.T) {
	for _, v := range []string{"dev", "development", "test", "local", " DEV ", "Development", "TEST", "Local"} {
		assert.True(t, erasure.IsDevEnvironment(v), v)
	}
	for _, v := range []string{"", " ", "production", "prod", "staging", "dev1", "devel", "development-like", "local-prod"} {
		assert.False(t, erasure.IsDevEnvironment(v), v)
	}
}

func TestLoadKeysFallsBackToPublicDevKeysInAnAllowlistedEnvironment(t *testing.T) {
	for _, appEnv := range []string{"dev", "development", "test", "local", " Dev ", "LOCAL"} {
		k, err := erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: appEnv}))
		require.NoError(t, err, appEnv)
		assert.True(t, k.Insecure())
		assert.Equal(t, erasure.DefaultKeyVersion, k.KeyVersion())
		assert.Len(t, k.CustomerRef("c"), 64)
	}

	k, err := erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: "dev", erasure.EnvRefKey: refKeyHex}))
	require.NoError(t, err)
	assert.True(t, k.Insecure(), "one dev key is enough to flag it")

	k, err = erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: "dev", erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: ledgerKeyHex}))
	require.NoError(t, err)
	assert.False(t, k.Insecure(), "real keys under an allowlisted environment are not insecure")
}

// captureLog routes the default slog logger to a buffer for one test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestDevKeysLogAWarningAndRealKeysDoNot(t *testing.T) {
	buf := captureLog(t)
	_, err := erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: "Dev"}))
	require.NoError(t, err)
	out := buf.String()
	assert.Contains(t, out, "level=WARN")
	assert.Contains(t, out, "public development key")
	assert.Contains(t, out, erasure.EnvRefKey)
	assert.Contains(t, out, erasure.EnvLedgerKey)
	assert.Equal(t, 1, strings.Count(out, "level=WARN"), "one warning per load")

	buf.Reset()
	_, err = erasure.LoadConsumerKeys(env(map[string]string{erasure.EnvAppEnv: "test"}))
	require.NoError(t, err)
	assert.Contains(t, buf.String(), erasure.EnvRefKey)
	assert.NotContains(t, buf.String(), erasure.EnvLedgerKey)

	buf.Reset()
	_, err = erasure.LoadKeys(env(map[string]string{erasure.EnvAppEnv: "dev", erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: ledgerKeyHex}))
	require.NoError(t, err)
	_, err = erasure.LoadConsumerKeys(env(map[string]string{erasure.EnvAppEnv: "production", erasure.EnvRefKey: refKeyHex}))
	require.NoError(t, err)
	assert.Empty(t, buf.String())
}

func TestLoadKeysRejectsTheRefKeyEqualToALedgerKey(t *testing.T) {
	_, err := erasure.LoadKeys(env(map[string]string{erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: refKeyHex}))
	assert.ErrorContains(t, err, "ERASURE_REF_KEY must differ from ERASURE_LEDGER_KEY")

	_, err = erasure.LoadKeys(env(map[string]string{
		erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: ledgerKeyHex, erasure.EnvLedgerKeysPrevious: "v0=" + refKeyHex,
	}))
	assert.ErrorContains(t, err, "must differ from the previous ledger key")

	k, err := erasure.LoadKeys(env(map[string]string{
		erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: ledgerKeyHex, erasure.EnvLedgerKeysPrevious: "v0=" + oldKeyHex,
	}))
	require.NoError(t, err)
	assert.NotNil(t, k)
}

func TestLoadKeysRejectsBadKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"ref not hex":         {map[string]string{erasure.EnvRefKey: "zz"}, "ERASURE_REF_KEY is not hex"},
		"ref too short":       {map[string]string{erasure.EnvRefKey: "abcd"}, "ERASURE_REF_KEY is 2 bytes, want at least 32"},
		"ledger too short":    {map[string]string{erasure.EnvLedgerKey: "abcd"}, "ERASURE_LEDGER_KEY is 2 bytes"},
		"bad version":         {map[string]string{erasure.EnvLedgerKeyVersion: "a b"}, "ERASURE_LEDGER_KEY_VERSION"},
		"previous no =":       {map[string]string{erasure.EnvLedgerKeysPrevious: "v0"}, "not version=hexkey"},
		"previous bad ver":    {map[string]string{erasure.EnvLedgerKeysPrevious: "a b=" + oldKeyHex}, "not version=hexkey"},
		"previous not hex":    {map[string]string{erasure.EnvLedgerKeysPrevious: "v0=zz"}, "ERASURE_LEDGER_KEYS_PREVIOUS is not hex"},
		"previous is current": {map[string]string{erasure.EnvLedgerKeysPrevious: "1=" + oldKeyHex}, "already the current key"},
		"previous twice":      {map[string]string{erasure.EnvLedgerKeysPrevious: "v0=" + oldKeyHex + ",v0=" + oldKeyHex}, "listed twice"},
	} {
		tc.env[erasure.EnvAppEnv] = "dev"
		_, err := erasure.LoadKeys(env(tc.env))
		assert.ErrorContains(t, err, tc.want, name)
	}
}

func TestLoadKeysReadsTheVersionsAndSkipsBlankPairs(t *testing.T) {
	k, err := erasure.LoadKeys(env(map[string]string{
		erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: ledgerKeyHex,
		erasure.EnvLedgerKeyVersion: " v2 ", erasure.EnvLedgerKeysPrevious: " v1=" + oldKeyHex + " , ,",
	}))
	require.NoError(t, err)
	assert.Equal(t, "v2", k.KeyVersion())
}

func TestLoadConsumerKeysNeedsOnlyTheRefKey(t *testing.T) {
	k, err := erasure.LoadConsumerKeys(env(map[string]string{erasure.EnvAppEnv: "production", erasure.EnvRefKey: refKeyHex}))
	require.NoError(t, err, "a plain consumer has no ledger key in its environment")
	assert.False(t, k.Insecure())
	assert.Equal(t, testKeys(t).CustomerRef("c"), k.CustomerRef("c"), "the same ref as customer-management computes")
}

func TestLoadConsumerKeysFailsClosedWithoutTheRefKey(t *testing.T) {
	for _, appEnv := range []string{"", "production", "prod", "staging", "unknown"} {
		_, err := erasure.LoadConsumerKeys(env(map[string]string{erasure.EnvAppEnv: appEnv, erasure.EnvLedgerKey: ledgerKeyHex}))
		require.ErrorIs(t, err, erasure.ErrKeysMissing, appEnv)
		assert.ErrorContains(t, err, erasure.EnvRefKey)
	}
}

func TestLoadConsumerKeysInADevEnvironmentAndWithBadKeys(t *testing.T) {
	k, err := erasure.LoadConsumerKeys(env(map[string]string{erasure.EnvAppEnv: "local"}))
	require.NoError(t, err)
	assert.True(t, k.Insecure())
	_, err = erasure.LoadConsumerKeys(env(map[string]string{erasure.EnvRefKey: "abcd"}))
	assert.ErrorContains(t, err, "ERASURE_REF_KEY is 2 bytes")
}

func TestTheJournalRefusesKeysWithoutTheLedgerKey(t *testing.T) {
	consumer, err := erasure.LoadConsumerKeys(env(map[string]string{erasure.EnvRefKey: refKeyHex}))
	require.NoError(t, err)
	store := newMemStore()
	w := erasure.NewWriter(consumer, store)
	_, err = w.AppendRequest(context.Background(), "req-1", "customer-1")
	assert.ErrorIs(t, err, erasure.ErrNoLedgerKey)
	_, err = w.AppendVoid(context.Background(), "req-1", consumer.CustomerRef("c"), "r", "who")
	assert.ErrorIs(t, err, erasure.ErrNoLedgerKey)
	_, err = erasure.NewReader(consumer, store, nil).Replay(context.Background())
	assert.ErrorIs(t, err, erasure.ErrNoLedgerKey)
	assert.Zero(t, store.puts)
}
