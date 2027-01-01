package repository_test

import (
	"context"
	"os"
	"testing"

	"tmf/pkg/containertest"
	"tmf/pkg/erasure"
)

// dbURL is the test database, set by TestMain.
var dbURL string

func TestMain(m *testing.M) {
	os.Exit(containertest.Run(m, func(ctx context.Context, s *containertest.Session) (err error) {
		dbURL, err = s.Postgres(ctx, "backstage", "backstage", "backstage")
		return err
	}))
}

// testKeys are the erasure keys of the tests: the public development key (APP_ENV=test).
var testKeys = func() *erasure.Keys {
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return keys
}()
