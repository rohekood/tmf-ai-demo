// Package s3journal is the adapter of the erasure journal's decided store (PERSONAL_DATA.md 4.11): a
// versioned, write-once (object lock) S3-compatible bucket next to the off-host backups, one object
// per entry. One Store satisfies both ports of pkg/erasure. The services build it with the
// append-only credential (they only call PutIfAbsent); the replay command builds it with a separate
// read-only credential (it only calls List and Get: it needs s3:ListBucketVersions, and a delete
// marker under requests/ or voids/ fails the replay, see List). The bucket, its versioning, its object lock
// and the two policies are provisioned by the operator, not by this package.
package s3journal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Environment variables of the adapter (docs/PRODUCTION_SECRETS.md).
const (
	EnvEndpoint      = "ERASURE_JOURNAL_ENDPOINT"       // host:port of the S3 API
	EnvBucket        = "ERASURE_JOURNAL_BUCKET"         // the write-once bucket
	EnvRegion        = "ERASURE_JOURNAL_REGION"         // optional
	EnvAccessKey     = "ERASURE_JOURNAL_ACCESS_KEY"     // the append-only (or read-only) credential
	EnvSecretKey     = "ERASURE_JOURNAL_SECRET_KEY"     //nolint:gosec // the name of a variable, not a secret
	EnvInsecure      = "ERASURE_JOURNAL_INSECURE"       // "true" for plain HTTP (tests only)
	EnvRetentionDays = "ERASURE_JOURNAL_RETENTION_DAYS" // optional per-object lock, see Config.Retention

	// maxObjectBytes bounds what Get reads: an entry is a few hundred bytes, so a larger object
	// is not one.
	maxObjectBytes = 1 << 20
)

// Config configures a Store.
type Config struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
	// Insecure uses plain HTTP instead of TLS; for tests only.
	Insecure bool
	// Retention, when positive, locks every object written in COMPLIANCE mode for that long, set by
	// the writer. Zero leaves it to the bucket's default retention (the recommended way, so the
	// append-only credential does not need the retention permission).
	Retention time.Duration
}

// ConfigFromEnv reads the Config from the environment variables above; the endpoint, bucket and the
// two keys are required.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		Endpoint: strings.TrimSpace(getenv(EnvEndpoint)), Bucket: strings.TrimSpace(getenv(EnvBucket)),
		Region: strings.TrimSpace(getenv(EnvRegion)), AccessKey: getenv(EnvAccessKey), SecretKey: getenv(EnvSecretKey),
	}
	for _, r := range []struct{ name, v string }{
		{EnvEndpoint, cfg.Endpoint}, {EnvBucket, cfg.Bucket}, {EnvAccessKey, cfg.AccessKey}, {EnvSecretKey, cfg.SecretKey},
	} {
		if r.v == "" {
			return Config{}, fmt.Errorf("%s is required", r.name)
		}
	}
	if v := strings.TrimSpace(getenv(EnvInsecure)); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be true or false, got %q", EnvInsecure, v)
		}
		cfg.Insecure = b
	}
	if v := strings.TrimSpace(getenv(EnvRetentionDays)); v != "" {
		days, err := strconv.Atoi(v)
		if err != nil || days <= 0 {
			return Config{}, fmt.Errorf("%s must be a positive number of days, got %q", EnvRetentionDays, v)
		}
		cfg.Retention = time.Duration(days) * 24 * time.Hour
	}
	return cfg, nil
}

// Store is the journal store over one bucket.
type Store struct {
	client    *minio.Client
	bucket    string
	retention time.Duration
	now       func() time.Time
}

// New builds a Store. It makes no request: the first call reports a bad endpoint or credential.
func New(cfg Config) (*Store, error) {
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: !cfg.Insecure,
		Region: cfg.Region,
	})
	if err != nil {
		return nil, fmt.Errorf("erasure journal store: %w", err)
	}
	return &Store{client: client, bucket: cfg.Bucket, retention: cfg.Retention, now: time.Now}, nil
}

// preconditionFailed is the S3 error code of a conditional write whose condition did not hold.
const preconditionFailed = "PreconditionFailed"

// PutIfAbsent writes body under key unless the key exists (If-None-Match: *); an existing object is
// success, so a retried append is idempotent and never overwrites. It returns after the store
// confirmed the write.
func (s *Store) PutIfAbsent(ctx context.Context, key string, body []byte) error {
	opts := minio.PutObjectOptions{ContentType: "application/json"}
	opts.SetMatchETagExcept("*")
	if s.retention > 0 {
		opts.Mode = minio.Compliance
		opts.RetainUntilDate = s.now().Add(s.retention)
	}
	_, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(body), int64(len(body)), opts)
	if err != nil && minio.ToErrorResponse(err).Code != preconditionFailed {
		return err
	}
	return nil
}

// ErrDeleteMarker is wrapped by the error List returns when the bucket holds a delete marker under
// the prefix. Object lock does not stop DeleteObject from adding a marker on a versioned bucket, and
// a marker hides the entry from a plain listing: a replay that ignored it would not re-erase that
// customer. The replay therefore fails (and the marker is logged at error level) until an operator
// has looked at it, rather than proceeding on a journal that may be incomplete.
var ErrDeleteMarker = errors.New("erasure journal: delete marker found")

// List returns the keys under prefix, each once. It lists object versions, not just current
// objects: a delete marker (a hidden entry) under the prefix makes it fail with ErrDeleteMarker,
// naming the keys. Otherwise the current version of a key is its latest non-marker version, which is
// what Get reads.
func (s *Store) List(ctx context.Context, prefix string) ([]string, error) {
	var keys, markers []string
	seen := map[string]bool{}
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: true}) {
		if obj.Err != nil {
			return nil, obj.Err
		}
		if obj.IsDeleteMarker {
			markers = append(markers, obj.Key)
			slog.Error("erasure journal: delete marker found, an entry may be hidden", "key", obj.Key, "version", obj.VersionID)
			continue
		}
		if !seen[obj.Key] {
			seen[obj.Key] = true
			keys = append(keys, obj.Key)
		}
	}
	if len(markers) > 0 {
		return nil, fmt.Errorf("%w under %q: %s", ErrDeleteMarker, prefix, strings.Join(markers, ", "))
	}
	return keys, nil
}

// Get returns the content of the current version of key (its latest non-marker version: a key whose
// latest version is a delete marker is an error, never an older version).
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = obj.Close() }()
	body, err := io.ReadAll(io.LimitReader(obj, maxObjectBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxObjectBytes {
		return nil, errors.New("object is larger than a journal entry can be")
	}
	return body, nil
}
