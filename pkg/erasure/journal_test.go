package erasure_test

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

// memStore is an in-memory journal store implementing both ports, with failure injection.
type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
	failPut error
	failList,
	failGet error
	failGetKey string
}

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) PutIfAbsent(_ context.Context, key string, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.puts++
	if m.failPut != nil {
		return m.failPut
	}
	if _, ok := m.objects[key]; !ok {
		m.objects[key] = append([]byte(nil), body...)
	}
	return nil
}

func (m *memStore) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failList != nil {
		return nil, m.failList
	}
	var keys []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func (m *memStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failGet != nil && (m.failGetKey == "" || m.failGetKey == key) {
		return nil, m.failGet
	}
	return m.objects[key], nil
}

func (m *memStore) put(key string, v any) {
	b, _ := json.Marshal(v)
	m.objects[key] = b
}

func TestAppendRequestWritesASignedEncryptedEntryUnderTheIdempotentKey(t *testing.T) {
	keys, store := testKeys(t), newMemStore()
	w := erasure.NewWriter(keys, store)

	e, err := w.AppendRequest(context.Background(), "req-1", "customer-1")
	require.NoError(t, err)

	ref := keys.CustomerRef("customer-1")
	assert.Equal(t, ref, e.CustomerRef)
	assert.Equal(t, "req-1", e.RequestID)
	assert.Equal(t, erasure.DefaultKeyVersion, e.KeyVersion)
	assert.NotContains(t, e.IDEncrypted, "customer-1", "the id is encrypted")
	assert.NotEmpty(t, e.Signature)
	assert.WithinDuration(t, time.Now(), e.RequestedAt, time.Minute)
	assert.Equal(t, time.UTC, e.RequestedAt.Location())

	require.Len(t, store.objects, 1)
	body, ok := store.objects[erasure.RequestKey(ref, "req-1")]
	require.True(t, ok, "the key is requests/<customer_ref>/<request_id>")
	assert.Equal(t, "requests/"+ref+"/req-1", erasure.RequestKey(ref, "req-1"))
	assert.NotContains(t, string(body), "customer-1")
	var fields map[string]any
	require.NoError(t, json.Unmarshal(body, &fields))
	assert.ElementsMatch(t, []string{"request_id", "customer_ref", "id_encrypted", "key_version", "requested_at", "signature"}, keysOf(fields))
}

func keysOf(m map[string]any) []string {
	var k []string
	for name := range m {
		k = append(k, name)
	}
	return k
}

func TestAppendRequestIsIdempotentPerRequestID(t *testing.T) {
	keys, store := testKeys(t), newMemStore()
	w := erasure.NewWriter(keys, store)
	_, err := w.AppendRequest(context.Background(), "req-1", "customer-1")
	require.NoError(t, err)
	first := string(store.objects[erasure.RequestKey(keys.CustomerRef("customer-1"), "req-1")])
	_, err = w.AppendRequest(context.Background(), "req-1", "customer-1")
	require.NoError(t, err)
	assert.Len(t, store.objects, 1, "the retry writes the same key")
	assert.Equal(t, first, string(store.objects[erasure.RequestKey(keys.CustomerRef("customer-1"), "req-1")]), "and does not overwrite")

	_, err = w.AppendRequest(context.Background(), "req-2", "customer-1")
	require.NoError(t, err)
	assert.Len(t, store.objects, 2, "a new request id is a new entry")
}

func TestAppendRequestFailsWhenTheStoreFails(t *testing.T) {
	store := newMemStore()
	store.failPut = errors.New("bucket unreachable")
	_, err := erasure.NewWriter(testKeys(t), store).AppendRequest(context.Background(), "req-1", "customer-1")
	require.ErrorIs(t, err, store.failPut, "a failed append fails the request: the delete must not go on")
	assert.ErrorContains(t, err, "append requests/")
}

func TestAppendRequestValidatesItsInput(t *testing.T) {
	store := newMemStore()
	w := erasure.NewWriter(testKeys(t), store)
	_, err := w.AppendRequest(context.Background(), "req-1", " ")
	assert.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
	for _, id := range []string{"", "a/b", "a b", strings.Repeat("x", 129), "a\nb"} {
		_, err = w.AppendRequest(context.Background(), id, "customer-1")
		assert.ErrorContains(t, err, "request id", id)
	}
	assert.Zero(t, store.puts, "nothing was written")
}

func TestAppendVoidWritesASignedEntry(t *testing.T) {
	keys, store := testKeys(t), newMemStore()
	w := erasure.NewWriter(keys, store)
	ref := keys.CustomerRef("customer-1")

	v, err := w.AppendVoid(context.Background(), "req-1", ref, "customer not eligible", "operator-7")
	require.NoError(t, err)
	assert.Equal(t, erasure.VoidEntry{
		RequestID: "req-1", CustomerRef: ref, Reason: "customer not eligible", VoidedBy: "operator-7",
		VoidedAt: v.VoidedAt, KeyVersion: erasure.DefaultKeyVersion, Signature: v.Signature,
	}, v)
	assert.NotEmpty(t, v.Signature)
	assert.Contains(t, store.objects, "voids/"+ref+"/req-1")
	assert.Equal(t, "voids/"+ref+"/req-1", erasure.VoidKey(ref, "req-1"))
}

func TestAppendVoidFailsWhenTheStoreFailsAndValidatesItsInput(t *testing.T) {
	keys, store := testKeys(t), newMemStore()
	w := erasure.NewWriter(keys, store)
	ref := keys.CustomerRef("c")
	cases := map[string][4]string{
		"request id":   {"a b", ref, "r", "who"},
		"customer_ref": {"req-1", "not-a-ref", "r", "who"},
		"reason":       {"req-1", ref, "  ", "who"},
		"voided_by":    {"req-1", ref, "r", ""},
	}
	for want, c := range cases {
		_, err := w.AppendVoid(context.Background(), c[0], c[1], c[2], c[3])
		assert.ErrorContains(t, err, want)
	}
	assert.Zero(t, store.puts)

	store.failPut = errors.New("down")
	_, err := w.AppendVoid(context.Background(), "req-1", ref, "r", "who")
	assert.ErrorIs(t, err, store.failPut)
}
