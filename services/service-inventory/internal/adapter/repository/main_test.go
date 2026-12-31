package repository_test

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	"tmf/pkg/erasure"

	"github.com/testcontainers/testcontainers-go"
	pgContainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// dbURL is the test database, set by TestMain.
var dbURL string

func TestMain(m *testing.M) {
	ctx := context.Background()

	pg, err := pgContainer.Run(ctx,
		"postgres:15",
		pgContainer.WithDatabase("backstage"),
		pgContainer.WithUsername("backstage"),
		pgContainer.WithPassword("backstage"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		log.Fatalf("failed to start postgres: %v", err)
	}

	connStr, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		log.Fatalf("failed to get postgres connection string: %v", err)
	}

	dbURL = connStr

	code := m.Run()

	if err := pg.Terminate(ctx); err != nil {
		log.Printf("failed to terminate container: %v", err)
	}

	os.Exit(code)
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
