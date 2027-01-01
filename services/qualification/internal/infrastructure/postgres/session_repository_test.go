package postgres_test

import (
	"context"
	"database/sql"
	"os"

	"testing"
	"time"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"
	"tmf/services/qualification/internal/infrastructure/postgres"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

func setupDB(t *testing.T) *sql.DB {
	dbURL := os.Getenv("POSTGRES_URL")
	if dbURL == "" {
		dbURL = "postgres://backstage:backstage@localhost:5432/backstage?sslmode=disable"
	}

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	_ = m.Up()

	db, err := sql.Open("postgres", dbURL)
	require.NoError(t, err)

	_, err = db.Exec("TRUNCATE TABLE qualification_sessions CASCADE")
	if err != nil {
		t.Logf("truncate failed: %v", err)
	}

	return db
}

// create stores session through CreateIfAbsent (the only write path), in a transaction opened by
// the transaction manager as the use case does, and returns its ID.
func create(t *testing.T, db *sql.DB, repo ports.SessionRepository, session *domain.QualificationSession) string {
	t.Helper()
	var inserted bool
	err := runTx(db, context.Background(), func(ctx context.Context) (err error) {
		inserted, err = repo.CreateIfAbsent(ctx, session)
		return err
	})
	require.NoError(t, err)
	require.True(t, inserted)
	return session.ID
}

func TestSessionRepository(t *testing.T) {
	ctx := context.Background()

	pgContainer, err := tcpostgres.Run(ctx,
		"postgres:15",
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		t.Fatalf("cannot start container (no container runtime?): %v", err)
	}
	defer func() {
		if err := pgContainer.Terminate(ctx); err != nil {
			t.Logf("failed to terminate pg container: %s", err)
		}
	}()

	connStr, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	_ = os.Setenv("POSTGRES_URL", connStr)

	db := setupDB(t)
	repo := postgres.NewSessionRepository(db)

	t.Run("Create and Get Session", func(t *testing.T) {
		custID := uuid.New().String()
		session := &domain.QualificationSession{
			CustomerID: custID,
			Address: domain.Address{
				Street: "123 Main St",
			},
			QualifiedOffers: []domain.QualifiedOffer{
				{
					OfferingID:  "off-1",
					Eligibility: "QUALIFIED",
					Price:       domain.Price{Amount: 10.0, Currency: "USD"},
				},
			},
			Status: "Active",
		}

		id := create(t, db, repo, session)
		assert.NotEmpty(t, id)

		retrieved, err := repo.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, id, retrieved.ID)
		assert.Equal(t, custID, retrieved.CustomerID)
		assert.Equal(t, "123 Main St", retrieved.Address.Street)
		assert.Len(t, retrieved.QualifiedOffers, 1)
		assert.Equal(t, "off-1", retrieved.QualifiedOffers[0].OfferingID)
	})

	t.Run("Create and Get Anonymous Session (no customer)", func(t *testing.T) {
		// Availability checks have no customer attached; an empty CustomerID
		// must persist as NULL rather than failing the UUID column.
		session := &domain.QualificationSession{
			CustomerID:      "",
			Address:         domain.Address{Street: "Kapa vkt"},
			QualifiedOffers: []domain.QualifiedOffer{},
			Status:          "Qualified",
		}

		id := create(t, db, repo, session)
		assert.NotEmpty(t, id)

		retrieved, err := repo.Get(ctx, id)
		require.NoError(t, err)
		assert.Empty(t, retrieved.CustomerID)
		assert.Equal(t, "Qualified", retrieved.Status)
	})

	t.Run("FindExpired", func(t *testing.T) {
		create(t, db, repo, &domain.QualificationSession{
			CustomerID: uuid.New().String(),
			Status:     "Active",
			ExpiresAt:  time.Now().UTC().Add(-1 * time.Hour),
		})
		create(t, db, repo, &domain.QualificationSession{
			CustomerID: uuid.New().String(),
			Status:     "Active",
			ExpiresAt:  time.Now().UTC().Add(1 * time.Hour),
		})

		expired, err := repo.FindExpired(ctx)
		require.NoError(t, err)
		assert.True(t, len(expired) >= 1)
	})

	t.Run("Not Found Errors", func(t *testing.T) {
		badID := uuid.New().String()
		_, err := repo.Get(ctx, badID)
		assert.Error(t, err)

	})

	t.Run("JSON Unmarshal Errors", func(t *testing.T) {
		badID := uuid.New().String()
		custID := uuid.New().String()
		_, err := db.ExecContext(ctx, "INSERT INTO qualification_sessions (id, customer_id, address, qualified_offers, status, created_at, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
			badID, custID, "123", "[]", "Active", time.Now().UTC(), time.Now().UTC().Add(time.Hour))
		require.NoError(t, err)

		_, err = repo.Get(ctx, badID)
		assert.ErrorContains(t, err, "failed to unmarshal address")

		_, err = db.ExecContext(ctx, "UPDATE qualification_sessions SET address = '{}', qualified_offers = '123' WHERE id = $1", badID)
		require.NoError(t, err)

		_, err = repo.Get(ctx, badID)
		assert.ErrorContains(t, err, "failed to unmarshal qualified offers")

		_, err = db.ExecContext(ctx, "UPDATE qualification_sessions SET expires_at = $1 WHERE id = $2", time.Now().UTC().Add(-time.Hour), badID)
		require.NoError(t, err)

		_, err = repo.FindExpired(ctx)
		assert.ErrorContains(t, err, "failed to unmarshal qualified offers")

		_, err = db.ExecContext(ctx, "UPDATE qualification_sessions SET address = '123', qualified_offers = '[]' WHERE id = $1", badID)
		require.NoError(t, err)

		_, err = repo.FindExpired(ctx)
		assert.ErrorContains(t, err, "failed to unmarshal address")
	})

	t.Run("DB Errors", func(t *testing.T) {
		dbBad, err := sql.Open("postgres", "postgres://user:pass@127.0.0.1:1/bad?sslmode=disable&connect_timeout=1")
		require.NoError(t, err)
		repoBad := postgres.NewSessionRepository(dbBad)

		err = runTx(dbBad, ctx, func(ctx context.Context) error {
			_, err := repoBad.CreateIfAbsent(ctx, &domain.QualificationSession{CustomerID: uuid.New().String()})
			return err
		})
		assert.ErrorContains(t, err, "failed to begin transaction")

		_, err = repoBad.Get(ctx, "some-id")
		assert.Error(t, err)

		_, err = repoBad.FindExpired(ctx)
		assert.Error(t, err)
	})
}
