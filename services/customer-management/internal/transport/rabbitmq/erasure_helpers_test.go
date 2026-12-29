package rabbitmq

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	kit "tmf/pkg/erasure"
	"tmf/services/customer-management/internal/privacy"
	"tmf/services/customer-management/internal/wiring"
)

// journalBucket is an in-memory erasure journal (the real one is a write-once S3 bucket).
type journalBucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	writer  *kit.Writer
}

func (j *journalBucket) PutIfAbsent(_ context.Context, key string, body []byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.objects[key]; !ok {
		j.objects[key] = body
	}
	return nil
}

func (j *journalBucket) AppendRequest(ctx context.Context, requestID, customerID string) (kit.RequestEntry, error) {
	return j.writer.AppendRequest(ctx, requestID, customerID)
}

func (j *journalBucket) AppendVoid(ctx context.Context, requestID, ref, reason, by string) (kit.VoidEntry, error) {
	return j.writer.AppendVoid(ctx, requestID, ref, reason, by)
}

func (j *journalBucket) keysWithPrefix(prefix string) []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	var keys []string
	for k := range j.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	return keys
}

// realEraser is the erasure service of the shared database with an in-memory journal.
func realEraser(t *testing.T) (*privacy.Service, *journalBucket) {
	t.Helper()
	env := map[string]string{
		kit.EnvRefKey:    "abababababababababababababababababababababababababababababababab",
		kit.EnvLedgerKey: "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd",
	}
	keys, err := kit.LoadKeys(func(n string) string { return env[n] })
	require.NoError(t, err)
	j := &journalBucket{objects: map[string][]byte{}}
	j.writer = kit.NewWriter(keys, j)
	return wiring.NewErasure(sharedDB, keys, j, []string{"account-payment"}, 7*24*time.Hour).Service, j
}
