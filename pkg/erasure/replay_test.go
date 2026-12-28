package erasure_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

type replayEnv struct {
	keys    *erasure.Keys
	store   *memStore
	writer  *erasure.Writer
	alerts  []erasure.Rejection
	reader  *erasure.Reader
	context context.Context
}

func newReplayEnv(t *testing.T) *replayEnv {
	t.Helper()
	e := &replayEnv{keys: testKeys(t), store: newMemStore(), context: context.Background()}
	e.writer = erasure.NewWriter(e.keys, e.store)
	e.reader = erasure.NewReader(e.keys, e.store, func(r erasure.Rejection) { e.alerts = append(e.alerts, r) })
	return e
}

func (e *replayEnv) replay(t *testing.T) *erasure.ReplaySet {
	t.Helper()
	set, err := e.reader.Replay(e.context)
	require.NoError(t, err)
	return set
}

func (e *replayEnv) request(t *testing.T, reqID, customerID string) erasure.RequestEntry {
	t.Helper()
	entry, err := e.writer.AppendRequest(e.context, reqID, customerID)
	require.NoError(t, err)
	return entry
}

func TestReplayReturnsTheDecryptedRequestsOldestFirst(t *testing.T) {
	e := newReplayEnv(t)
	e.request(t, "req-1", "customer-1")
	time.Sleep(2 * time.Millisecond)
	e.request(t, "req-2", "customer-2")

	set := e.replay(t)
	require.Len(t, set.Requests, 2)
	assert.Equal(t, "customer-1", set.Requests[0].CustomerID)
	assert.Equal(t, e.keys.CustomerRef("customer-1"), set.Requests[0].CustomerRef)
	assert.Equal(t, "req-1", set.Requests[0].RequestID)
	assert.Equal(t, erasure.DefaultKeyVersion, set.Requests[0].KeyVersion)
	assert.Equal(t, "customer-2", set.Requests[1].CustomerID)
	assert.True(t, set.Requests[0].RequestedAt.Before(set.Requests[1].RequestedAt))
	assert.Empty(t, set.Voided)
	assert.Empty(t, set.Rejected)
	assert.Empty(t, e.alerts)
}

func TestReplaySkipsAVoidedRequest(t *testing.T) {
	e := newReplayEnv(t)
	entry := e.request(t, "req-1", "customer-1")
	e.request(t, "req-2", "customer-1")
	_, err := e.writer.AppendVoid(e.context, "req-1", entry.CustomerRef, "mistaken", "op-1")
	require.NoError(t, err)

	set := e.replay(t)
	require.Len(t, set.Requests, 1)
	assert.Equal(t, "req-2", set.Requests[0].RequestID, "a void cancels its own request only")
	require.Len(t, set.Voided, 1)
	assert.Equal(t, "req-1", set.Voided[0].RequestID)
	assert.Empty(t, e.alerts)
}

func TestReplayIgnoresAndAlertsOnAnUnsignedRequest(t *testing.T) {
	e := newReplayEnv(t)
	ref := e.keys.CustomerRef("victim")
	planted := erasure.RequestEntry{
		RequestID: "planted", CustomerRef: ref, IDEncrypted: "AAAA", KeyVersion: erasure.DefaultKeyVersion,
		RequestedAt: time.Now().UTC(),
	}
	e.store.put(erasure.RequestKey(ref, "planted"), planted)

	set := e.replay(t)
	assert.Empty(t, set.Requests, "a planted request erases nobody")
	require.Len(t, set.Rejected, 1)
	assert.Equal(t, erasure.RequestKey(ref, "planted"), set.Rejected[0].Key)
	assert.Equal(t, "signature missing or invalid", set.Rejected[0].Reason)
	assert.Equal(t, set.Rejected, e.alerts, "and it is alerted")
}

func TestReplayIgnoresAnUnsignedVoidSoItCannotSuppressAnErasure(t *testing.T) {
	e := newReplayEnv(t)
	entry := e.request(t, "req-1", "customer-1")
	e.store.put(erasure.VoidKey(entry.CustomerRef, "req-1"), erasure.VoidEntry{
		RequestID: "req-1", CustomerRef: entry.CustomerRef, Reason: "planted", VoidedBy: "attacker",
		VoidedAt: time.Now().UTC(), KeyVersion: erasure.DefaultKeyVersion,
	})

	set := e.replay(t)
	require.Len(t, set.Requests, 1, "the erasure still happens")
	assert.Empty(t, set.Voided)
	require.Len(t, set.Rejected, 1)
	assert.Equal(t, erasure.VoidKey(entry.CustomerRef, "req-1"), set.Rejected[0].Key)
	assert.Equal(t, "signature missing or invalid", set.Rejected[0].Reason)
	assert.Len(t, e.alerts, 1)
}

func TestReplayIgnoresAVoidSignedWithAnotherKey(t *testing.T) {
	e := newReplayEnv(t)
	entry := e.request(t, "req-1", "customer-1")
	foreign, err := erasure.LoadKeys(env(map[string]string{erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: strings.Repeat("99", 32)}))
	require.NoError(t, err)
	_, err = erasure.NewWriter(foreign, e.store).AppendVoid(e.context, "req-1", entry.CustomerRef, "foreign", "attacker")
	require.NoError(t, err)

	set := e.replay(t)
	assert.Len(t, set.Requests, 1)
	require.Len(t, set.Rejected, 1)
}

func TestReplayIgnoresObjectsWithAnUnknownKeyVersion(t *testing.T) {
	e := newReplayEnv(t)
	other, err := erasure.LoadKeys(env(map[string]string{
		erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: ledgerKeyHex, erasure.EnvLedgerKeyVersion: "v9",
	}))
	require.NoError(t, err)
	w := erasure.NewWriter(other, e.store)
	entry, err := w.AppendRequest(e.context, "req-1", "customer-1")
	require.NoError(t, err)
	_, err = w.AppendVoid(e.context, "req-1", entry.CustomerRef, "r", "op")
	require.NoError(t, err)

	set := e.replay(t)
	assert.Empty(t, set.Requests)
	assert.Empty(t, set.Voided)
	require.Len(t, set.Rejected, 2)
	for _, r := range set.Rejected {
		assert.Equal(t, `unknown key_version "v9"`, r.Reason)
	}
}

func TestReplayReadsEntriesWrittenUnderAnOlderKeyVersion(t *testing.T) {
	e := newReplayEnv(t)
	e.request(t, "req-old", "customer-1")
	rotated, err := erasure.LoadKeys(env(map[string]string{
		erasure.EnvRefKey: refKeyHex, erasure.EnvLedgerKey: strings.Repeat("77", 32), erasure.EnvLedgerKeyVersion: "2",
		erasure.EnvLedgerKeysPrevious: erasure.DefaultKeyVersion + "=" + ledgerKeyHex,
	}))
	require.NoError(t, err)
	_, err = erasure.NewWriter(rotated, e.store).AppendRequest(e.context, "req-new", "customer-2")
	require.NoError(t, err)

	set, err := erasure.NewReader(rotated, e.store, nil).Replay(e.context)
	require.NoError(t, err)
	require.Len(t, set.Requests, 2)
	versions := []string{set.Requests[0].KeyVersion, set.Requests[1].KeyVersion}
	assert.ElementsMatch(t, []string{"1", "2"}, versions)
	assert.Empty(t, set.Rejected)
}

func TestReplayRejectsTamperedAndMisfiledObjects(t *testing.T) {
	e := newReplayEnv(t)
	good := e.request(t, "req-1", "customer-1")
	goodKey := erasure.RequestKey(good.CustomerRef, "req-1")

	tamper := func(mod func(*erasure.RequestEntry)) []byte {
		entry := good
		mod(&entry)
		b, _ := json.Marshal(entry)
		return b
	}
	otherRef := e.keys.CustomerRef("someone-else")
	e.store.objects["requests/not-json"] = []byte("{")
	e.store.objects[goodKey] = tamper(func(r *erasure.RequestEntry) { r.RequestedAt = r.RequestedAt.Add(time.Hour) })
	e.store.objects[erasure.RequestKey(otherRef, "req-1")] = tamper(func(*erasure.RequestEntry) {}) // right content, wrong key
	e.store.objects["requests/"+good.CustomerRef+"/bad id"] = tamper(func(r *erasure.RequestEntry) { r.RequestID = "bad id" })
	e.store.objects["requests/short/req-1"] = tamper(func(r *erasure.RequestEntry) { r.CustomerRef = "short" })

	set := e.replay(t)
	assert.Empty(t, set.Requests)
	reasons := map[string]string{}
	for _, r := range set.Rejected {
		reasons[r.Key] = r.Reason
	}
	assert.Len(t, reasons, 5)
	assert.Equal(t, "signature missing or invalid", reasons[goodKey])
	assert.Equal(t, "object key does not match request_id and customer_ref", reasons[erasure.RequestKey(otherRef, "req-1")])
	assert.Equal(t, "object key does not match request_id and customer_ref", reasons["requests/"+good.CustomerRef+"/bad id"])
	assert.Equal(t, "object key does not match request_id and customer_ref", reasons["requests/short/req-1"])
	assert.Contains(t, reasons["requests/not-json"], "not a request entry")
}

func TestReplayRejectsASignedEntryWhoseIdDoesNotCheckOut(t *testing.T) {
	// A holder of the ledger key can sign anything, but an entry is still refused when its id cannot
	// be opened or does not hash to its customer_ref: replay never erases a customer the entry does not name.
	e := newReplayEnv(t)
	good := e.request(t, "req-1", "customer-1")
	key := erasure.RequestKey(good.CustomerRef, "req-1")
	other := e.request(t, "req-2", "customer-2")

	nonHex := good
	nonHex.Signature = "zz-not-hex"
	e.store.put(key, nonHex)
	assert.Contains(t, rejectionReasons(e.replay(t)), "signature missing or invalid")

	for want, mod := range map[string]func(*erasure.RequestEntry){
		"id is not a sealed value":  func(r *erasure.RequestEntry) { r.IDEncrypted = "!!!not base64!!!" },
		"id is not a sealed value ": func(r *erasure.RequestEntry) { r.IDEncrypted = "QUJD" },            // shorter than a nonce
		"id does not decrypt":       func(r *erasure.RequestEntry) { r.IDEncrypted = other.IDEncrypted }, // bound to req-2
		"customer_ref is not the HMAC of the id": func(r *erasure.RequestEntry) {
			r.IDEncrypted = erasure.SealForTest(e.keys, "customer-2", r.RequestID, r.CustomerRef, r.KeyVersion)
		},
	} {
		entry := good
		mod(&entry)
		e.store.put(key, erasure.SignRequestForTest(e.keys, entry))
		reasons := rejectionReasons(e.replay(t))
		assert.Contains(t, reasons, strings.TrimSpace(want))
	}
}

func rejectionReasons(set *erasure.ReplaySet) []string {
	var r []string
	for _, rej := range set.Rejected {
		r = append(r, rej.Reason)
	}
	return r
}

func TestReplayFailsOnAStoreFailure(t *testing.T) {
	e := newReplayEnv(t)
	e.request(t, "req-1", "customer-1")

	e.store.failList = errors.New("list down")
	_, err := e.reader.Replay(e.context)
	assert.ErrorIs(t, err, e.store.failList)
	assert.ErrorContains(t, err, "list voids")
	e.store.failList = nil

	e.store.failGet = errors.New("get down")
	_, err = e.reader.Replay(e.context)
	assert.ErrorIs(t, err, e.store.failGet, "a request that cannot be read stops replay")
	assert.ErrorContains(t, err, "read requests/")
}

func TestReplayFailsWhenOnlyTheRequestListingOrAVoidReadFails(t *testing.T) {
	e := newReplayEnv(t)
	entry := e.request(t, "req-1", "customer-1")
	_, err := e.writer.AppendVoid(e.context, "req-1", entry.CustomerRef, "r", "op")
	require.NoError(t, err)

	e.store.failGet, e.store.failGetKey = errors.New("void unreadable"), erasure.VoidKey(entry.CustomerRef, "req-1")
	_, err = e.reader.Replay(e.context)
	assert.ErrorContains(t, err, "read voids/")

	e.store.failGet = nil
	listFails := &listPrefixFails{memStore: e.store, prefix: erasure.RequestPrefix}
	_, err = erasure.NewReader(e.keys, listFails, nil).Replay(e.context)
	assert.ErrorContains(t, err, "list requests")
}

type listPrefixFails struct {
	*memStore
	prefix string
}

func (l *listPrefixFails) List(ctx context.Context, prefix string) ([]string, error) {
	if prefix == l.prefix {
		return nil, errors.New("requests listing down")
	}
	return l.memStore.List(ctx, prefix)
}

func TestReplayWithoutAnAlertHookLogsAndContinues(t *testing.T) {
	e := newReplayEnv(t)
	e.store.objects["requests/junk/x"] = []byte("{}")
	set, err := erasure.NewReader(e.keys, e.store, nil).Replay(e.context)
	require.NoError(t, err)
	assert.Len(t, set.Rejected, 1)
}

func TestReplayIgnoresAnOrphanVoid(t *testing.T) {
	e := newReplayEnv(t)
	ref := e.keys.CustomerRef("nobody")
	_, err := e.writer.AppendVoid(e.context, "no-such-request", ref, "r", "op")
	require.NoError(t, err)
	set := e.replay(t)
	assert.Empty(t, set.Requests)
	assert.Empty(t, set.Voided)
	assert.Empty(t, set.Rejected)
}

func TestReplayRejectsAVoidWithABadKeyOrBody(t *testing.T) {
	e := newReplayEnv(t)
	e.store.objects["voids/x/y"] = []byte("{")
	ref := e.keys.CustomerRef("c")
	e.store.put("voids/"+ref+"/wrong-name", erasure.VoidEntry{RequestID: "other", CustomerRef: ref})
	set := e.replay(t)
	require.Len(t, set.Rejected, 2)
	reasons := rejectionReasons(set)
	assert.Contains(t, reasons[0]+reasons[1], "not a void entry")
	assert.Contains(t, reasons[0]+reasons[1], "object key does not match request_id and customer_ref")
}
