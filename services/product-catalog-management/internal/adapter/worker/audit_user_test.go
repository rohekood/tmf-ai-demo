package worker_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/adapter/worker"
)

// GAP-016: the relay is a worker, so the status writes of a batch are audited as the system
// user, whatever user the relayed event was raised for.
func TestOutboxWorker_ProcessBatch_AuditsTheSystemUser(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, sharedDB.Exec("CREATE DATABASE auditworker").Error)
	t.Cleanup(func() { _ = sharedDB.Exec("DROP DATABASE IF EXISTS auditworker WITH (FORCE)").Error })
	url := strings.Replace(sharedConn, "/testdb", "/auditworker", 1)
	dir, err := filepath.Abs("../repository/migrations")
	require.NoError(t, err)
	_, err = os.Stat(dir)
	require.NoError(t, err)
	m, err := migrate.New("file://"+dir, url)
	require.NoError(t, err)
	require.NoError(t, m.Up())
	_, _ = m.Close()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	event := &repository.OutboxEventModel{RoutingKey: "evt.audit", Payload: json.RawMessage(`{}`),
		Headers: json.RawMessage(`{"user":"alice"}`), Status: repository.StatusPending}
	require.NoError(t, db.Create(event).Error)
	mockPub := new(MockRabbitMQPublisher)
	mockPub.On("Publish", mock.Anything, "ex", "evt.audit", mock.Anything).Return(nil).Once()

	worker.NewOutboxWorker(db, publisher.NewRabbitMQPublisher(mockPub, "ex")).ProcessBatch(ctx)

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions
		WHERE table_name = 'outbox_events' AND action = 'U'`).Scan(&users).Error)
	assert.Equal(t, []string{repository.SystemUser}, users)
	assert.Equal(t, "system.product-catalog-management", repository.SystemUser)
}

// A batch that cannot set the audit user does not publish anything.
func TestOutboxWorker_ProcessBatch_StopsWhenTheAuditUserCannotBeSet(t *testing.T) {
	db, err := gorm.Open(gormPostgres.Open(sharedConn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	// Fail only the set_config statement, so Begin succeeds and the batch stops at the user.
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail-set-config", func(d *gorm.DB) {
		if strings.Contains(d.Statement.SQL.String(), "set_config") {
			_ = d.AddError(assert.AnError)
		}
	}))
	t.Cleanup(func() { _ = sqlDB.Close() })
	mockPub := new(MockRabbitMQPublisher) // no expectations: any Publish fails the test
	worker.NewOutboxWorker(db, publisher.NewRabbitMQPublisher(mockPub, "ex")).ProcessBatch(context.Background())
	mockPub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}
