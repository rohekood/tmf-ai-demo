package repository

import (
	"context"
	"reflect"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func auditedSaga() *domain.SagaInstance {
	customerID := uuid.New().String()
	return &domain.SagaInstance{
		ID: uuid.New().String(), CartID: uuid.New().String(), CustomerID: &customerID,
		CurrentStep: domain.StepInventory, Status: domain.SagaStatusInProgress,
		Payload: []byte(`{}`), History: []byte(`[]`), CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
}

func sagaAuditUsers(t *testing.T, db *gorm.DB, action string) []string {
	t.Helper()
	var users []string
	must(t, db.Raw(`SELECT user_name FROM audit.logged_actions
		WHERE table_name = 'saga_instances' AND action = ? ORDER BY action_tstamp_clk`, action).Scan(&users).Error)
	return users
}

func asUser(user string) context.Context {
	return context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, user)
}

// GAP-016: Create and Update write the acting user to audit.logged_actions, on the transaction
// that writes the saga.
func TestSagaRepository_AuditsTheActingUser(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(5)
	repo := NewSagaRepository(db)

	saga := auditedSaga()
	must(t, repo.Create(asUser("alice"), saga, nil))
	saga.Status = domain.SagaStatusCompleted
	must(t, repo.Update(asUser("bob"), saga, nil))

	wantUsers(t, sagaAuditUsers(t, db, "I"), "alice")
	wantUsers(t, sagaAuditUsers(t, db, "U"), "bob")
}

// An Update made inside InTx (the saga handlers lock the saga first) is still audited with the
// acting user: the setting is applied in the savepoint of the outer transaction.
func TestSagaRepository_AuditsTheActingUserInsideInTx(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	saga := auditedSaga()
	must(t, repo.Create(asUser("alice"), saga, nil))

	ctx := asUser("carol")
	must(t, repo.InTx(ctx, func(ctx context.Context) error {
		saga.Status = domain.SagaStatusFailed
		return repo.Update(ctx, saga, nil)
	}))
	wantUsers(t, sagaAuditUsers(t, db, "U"), "carol")
}

// Work without a user in its context (the timeout monitor, provider replies) is the service's own.
func TestSagaRepository_NoUserAuditsTheSystemUser(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	saga := auditedSaga()
	must(t, repo.Create(context.Background(), saga, nil))
	saga.Status = domain.SagaStatusTimedOut
	must(t, repo.Update(context.Background(), saga, nil))

	wantUsers(t, sagaAuditUsers(t, db, "I"), "system.pocv")
	wantUsers(t, sagaAuditUsers(t, db, "U"), "system.pocv")
	if SystemUser != "system.pocv" {
		t.Errorf("SystemUser = %q", SystemUser)
	}
}

// set_config(..., true) is transaction-local: it does not leak to the pooled connection, so a
// write outside the repository's transaction records the database role, not the last user.
func TestSagaRepository_AuditUserDoesNotLeakAcrossPooledConnections(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(1) // the very next statement reuses the connection the tx just released
	repo := NewSagaRepository(db)
	must(t, repo.Create(asUser("alice"), auditedSaga(), nil))

	must(t, db.Exec(`UPDATE saga_instances SET current_step = current_step`).Error)
	wantUsers(t, sagaAuditUsers(t, db, "U"), "postgres")
}

func TestSagaRepository_WritesFailWhenTheAuditUserCannotBeSet(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	saga := auditedSaga()
	must(t, repo.Create(context.Background(), saga, nil))
	must(t, db.Exec(`CREATE FUNCTION public.set_config(text, text, boolean) RETURNS text
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no audit user'; END $$`).Error)
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(1)
	must(t, db.Exec(`SET search_path = public, pg_catalog`).Error)

	if repo.Create(context.Background(), auditedSaga(), nil) == nil {
		t.Error("Create must fail when the audit user cannot be set")
	}
	if repo.Update(context.Background(), saga, nil) == nil {
		t.Error("Update must fail when the audit user cannot be set")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func wantUsers(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("audit users = %v, want %v", got, want)
	}
}
