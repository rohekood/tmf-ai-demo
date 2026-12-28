package s3journal_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"tmf/pkg/erasure"
	"tmf/pkg/erasure/s3journal"
)

// The adapter is tested against a real S3-compatible server with object lock. MinIO, the usual
// choice, is no longer pullable from Docker Hub or Quay without credentials, so the tests run
// SeaweedFS (Apache-2.0), pinned by version: it implements object lock, versioning and the
// conditional write (If-None-Match: *) the adapter relies on.
const (
	seaweedImage = "chrislusf/seaweedfs:4.59"
	accessKey    = "journalkey"
	secretKey    = "journalsecret"
)

var endpoint string

func TestMain(m *testing.M) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        seaweedImage,
			Cmd:          []string{"mini", "-dir=/data"},
			Env:          map[string]string{"AWS_ACCESS_KEY_ID": accessKey, "AWS_SECRET_ACCESS_KEY": secretKey},
			ExposedPorts: []string{"8333/tcp"},
			WaitingFor:   wait.ForListeningPort("8333/tcp").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		log.Fatalf("start the S3 server: %v", err)
	}
	host, err := c.Host(ctx)
	if err != nil {
		log.Fatalf("host: %v", err)
	}
	port, err := c.MappedPort(ctx, "8333/tcp")
	if err != nil {
		log.Fatalf("port: %v", err)
	}
	endpoint = fmt.Sprintf("%s:%s", host, port.Port())
	code := m.Run()
	_ = c.Terminate(ctx)
	os.Exit(code)
}

// newBucket creates a bucket with object lock (and so versioning), the way the operator provisions
// the journal bucket, and returns its name.
func newBucket(t *testing.T, name string) {
	t.Helper()
	admin, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(accessKey, secretKey, "")})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return admin.MakeBucket(context.Background(), name, minio.MakeBucketOptions{ObjectLocking: true}) == nil
	}, time.Minute, time.Second)
}

func store(t *testing.T, bucket string, mod func(*s3journal.Config)) *s3journal.Store {
	t.Helper()
	cfg := s3journal.Config{Endpoint: endpoint, Bucket: bucket, AccessKey: accessKey, SecretKey: secretKey, Insecure: true}
	if mod != nil {
		mod(&cfg)
	}
	s, err := s3journal.New(cfg)
	require.NoError(t, err)
	return s
}

func TestPutIfAbsentIsIdempotentAndNeverOverwrites(t *testing.T) {
	ctx := context.Background()
	newBucket(t, "idempotent")
	s := store(t, "idempotent", nil)

	require.NoError(t, s.PutIfAbsent(ctx, "requests/ref/req-1", []byte("first")))
	require.NoError(t, s.PutIfAbsent(ctx, "requests/ref/req-1", []byte("second")), "a retried append succeeds")

	got, err := s.Get(ctx, "requests/ref/req-1")
	require.NoError(t, err)
	assert.Equal(t, "first", string(got), "the second append did not overwrite")
}

func TestListAndGet(t *testing.T) {
	ctx := context.Background()
	newBucket(t, "listing")
	s := store(t, "listing", nil)
	require.NoError(t, s.PutIfAbsent(ctx, "requests/a/1", []byte("x")))
	require.NoError(t, s.PutIfAbsent(ctx, "requests/b/2", []byte("y")))
	require.NoError(t, s.PutIfAbsent(ctx, "voids/a/1", []byte("z")))

	keys, err := s.List(ctx, erasure.RequestPrefix)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"requests/a/1", "requests/b/2"}, keys)
	keys, err = s.List(ctx, erasure.VoidPrefix)
	require.NoError(t, err)
	assert.Equal(t, []string{"voids/a/1"}, keys)
	keys, err = s.List(ctx, "nothing/")
	require.NoError(t, err)
	assert.Empty(t, keys)

	_, err = s.Get(ctx, "requests/missing/1")
	assert.Error(t, err)
	_, err = s.Get(ctx, "")
	assert.Error(t, err, "an empty key is refused before any request")
}

func TestGetRefusesAnObjectLargerThanAnEntry(t *testing.T) {
	ctx := context.Background()
	newBucket(t, "large")
	s := store(t, "large", nil)
	require.NoError(t, s.PutIfAbsent(ctx, "requests/a/big", make([]byte, 1<<20+1)))
	_, err := s.Get(ctx, "requests/a/big")
	assert.ErrorContains(t, err, "larger than a journal entry")
}

func TestPutWithRetentionLocksTheObject(t *testing.T) {
	ctx := context.Background()
	newBucket(t, "locked")
	s := store(t, "locked", func(c *s3journal.Config) { c.Retention = 48 * time.Hour })
	require.NoError(t, s.PutIfAbsent(ctx, "requests/a/1", []byte("x")))

	admin, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(accessKey, secretKey, "")})
	require.NoError(t, err)
	mode, until, err := admin.GetObjectRetention(ctx, "locked", "requests/a/1", "")
	require.NoError(t, err)
	assert.Equal(t, minio.Compliance, *mode)
	assert.WithinDuration(t, time.Now().Add(48*time.Hour), *until, time.Minute)
}

func TestErrorsFromTheServer(t *testing.T) {
	ctx := context.Background()
	s := store(t, "no-such-bucket", nil)
	assert.Error(t, s.PutIfAbsent(ctx, "requests/a/1", []byte("x")))
	_, err := s.List(ctx, "requests/")
	assert.Error(t, err)
	_, err = s.Get(ctx, "requests/a/1")
	assert.Error(t, err)

	bad := store(t, "idempotent", func(c *s3journal.Config) { c.SecretKey = "wrong" })
	assert.Error(t, bad.PutIfAbsent(ctx, "requests/a/1", []byte("x")))
}

func TestNewRejectsABadEndpoint(t *testing.T) {
	_, err := s3journal.New(s3journal.Config{Endpoint: "http://not valid/", Bucket: "b"})
	assert.ErrorContains(t, err, "erasure journal store")
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{
		s3journal.EnvEndpoint: " s3.example:9000 ", s3journal.EnvBucket: "journal", s3journal.EnvRegion: "eu-1",
		s3journal.EnvAccessKey: "ak", s3journal.EnvSecretKey: "sk", s3journal.EnvInsecure: "true", s3journal.EnvRetentionDays: "30",
	}
	get := func(name string) string { return env[name] }
	cfg, err := s3journal.ConfigFromEnv(get)
	require.NoError(t, err)
	assert.Equal(t, s3journal.Config{
		Endpoint: "s3.example:9000", Bucket: "journal", Region: "eu-1", AccessKey: "ak", SecretKey: "sk",
		Insecure: true, Retention: 30 * 24 * time.Hour,
	}, cfg)

	for _, required := range []string{s3journal.EnvEndpoint, s3journal.EnvBucket, s3journal.EnvAccessKey, s3journal.EnvSecretKey} {
		saved := env[required]
		delete(env, required)
		_, err := s3journal.ConfigFromEnv(get)
		assert.EqualError(t, err, required+" is required")
		env[required] = saved
	}

	env[s3journal.EnvInsecure] = "maybe"
	_, err = s3journal.ConfigFromEnv(get)
	assert.ErrorContains(t, err, s3journal.EnvInsecure)
	env[s3journal.EnvInsecure] = ""
	for _, bad := range []string{"x", "0", "-3"} {
		env[s3journal.EnvRetentionDays] = bad
		_, err = s3journal.ConfigFromEnv(get)
		assert.ErrorContains(t, err, s3journal.EnvRetentionDays)
	}
	env[s3journal.EnvRetentionDays] = ""
	cfg, err = s3journal.ConfigFromEnv(get)
	require.NoError(t, err)
	assert.False(t, cfg.Insecure)
	assert.Zero(t, cfg.Retention)
}

// The whole journal over the real bucket: the writer appends, a void cancels one request, the reader
// replays the rest, and an object planted with no signature is ignored and alerted.
func TestJournalRoundTripThroughTheBucket(t *testing.T) {
	ctx := context.Background()
	newBucket(t, "roundtrip")
	s := store(t, "roundtrip", nil)
	keys, err := erasure.LoadKeys(func(k string) string {
		return map[string]string{
			erasure.EnvRefKey: strings.Repeat("ab", 32), erasure.EnvLedgerKey: strings.Repeat("cd", 32),
		}[k]
	})
	require.NoError(t, err)
	w := erasure.NewWriter(keys, s)

	e1, err := w.AppendRequest(ctx, "req-1", "customer-1")
	require.NoError(t, err)
	_, err = w.AppendRequest(ctx, "req-1", "customer-1") // a retried append
	require.NoError(t, err)
	_, err = w.AppendRequest(ctx, "req-2", "customer-2")
	require.NoError(t, err)
	_, err = w.AppendVoid(ctx, "req-2", keys.CustomerRef("customer-2"), "refused after the append", "customer-management")
	require.NoError(t, err)
	require.NoError(t, s.PutIfAbsent(ctx, erasure.RequestKey(e1.CustomerRef, "planted"), []byte(`{"request_id":"planted"}`)))

	var alerts []erasure.Rejection
	set, err := erasure.NewReader(keys, s, func(r erasure.Rejection) { alerts = append(alerts, r) }).Replay(ctx)
	require.NoError(t, err)
	require.Len(t, set.Requests, 1)
	assert.Equal(t, "customer-1", set.Requests[0].CustomerID)
	require.Len(t, set.Voided, 1)
	assert.Equal(t, "req-2", set.Voided[0].RequestID)
	require.Len(t, alerts, 1)
	assert.Equal(t, erasure.RequestKey(e1.CustomerRef, "planted"), alerts[0].Key)
}

// Object lock does not stop DeleteObject on a versioned bucket from adding a delete marker. The
// listing must see it (SeaweedFS implements ListObjectVersions and delete markers) and fail the
// replay instead of silently losing the entry.
func TestListFailsOnADeleteMarkerAndReplayDoesNotProceed(t *testing.T) {
	ctx := context.Background()
	newBucket(t, "markers")
	s := store(t, "markers", func(c *s3journal.Config) { c.Retention = 48 * time.Hour })
	keys, err := erasure.LoadKeys(func(k string) string {
		return map[string]string{erasure.EnvRefKey: strings.Repeat("ab", 32), erasure.EnvLedgerKey: strings.Repeat("cd", 32)}[k]
	})
	require.NoError(t, err)
	w := erasure.NewWriter(keys, s)
	e1, err := w.AppendRequest(ctx, "req-1", "customer-1")
	require.NoError(t, err)
	_, err = w.AppendRequest(ctx, "req-2", "customer-2")
	require.NoError(t, err)

	listed, err := s.List(ctx, erasure.RequestPrefix)
	require.NoError(t, err)
	assert.Len(t, listed, 2, "no marker yet")

	// An administrator deletes one entry: the locked version stays, a marker hides it.
	admin, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(accessKey, secretKey, "")})
	require.NoError(t, err)
	hidden := erasure.RequestKey(e1.CustomerRef, "req-1")
	require.NoError(t, admin.RemoveObject(ctx, "markers", hidden, minio.RemoveObjectOptions{}))

	var versions []minio.ObjectInfo
	for o := range admin.ListObjects(ctx, "markers", minio.ListObjectsOptions{Prefix: hidden, WithVersions: true}) {
		require.NoError(t, o.Err)
		versions = append(versions, o)
	}
	require.Len(t, versions, 2, "the locked version and the marker")

	_, err = s.List(ctx, erasure.RequestPrefix)
	require.ErrorIs(t, err, s3journal.ErrDeleteMarker)
	assert.ErrorContains(t, err, hidden)
	_, err = s.Get(ctx, hidden)
	assert.Error(t, err, "Get never answers with an older version when the latest is a marker")

	set, err := erasure.NewReader(keys, s, nil).Replay(ctx)
	require.ErrorIs(t, err, s3journal.ErrDeleteMarker)
	assert.Nil(t, set, "replay does not proceed on a journal with a hidden entry")

	// A marker under requests/ does not fail the listing of an unrelated prefix.
	_, err = s.List(ctx, erasure.VoidPrefix)
	assert.NoError(t, err)
}

func TestListReturnsEachKeyOnceWhenItHasSeveralVersions(t *testing.T) {
	ctx := context.Background()
	newBucket(t, "versions")
	s := store(t, "versions", nil)
	admin, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(accessKey, secretKey, "")})
	require.NoError(t, err)
	for _, body := range []string{"one", "two"} { // an admin overwrite: a second version
		_, err = admin.PutObject(ctx, "versions", "requests/a/1", strings.NewReader(body), int64(len(body)), minio.PutObjectOptions{})
		require.NoError(t, err)
	}
	listed, err := s.List(ctx, erasure.RequestPrefix)
	require.NoError(t, err)
	assert.Equal(t, []string{"requests/a/1"}, listed)
	got, err := s.Get(ctx, "requests/a/1")
	require.NoError(t, err)
	assert.Equal(t, "two", string(got), "Get reads the latest version")
}
