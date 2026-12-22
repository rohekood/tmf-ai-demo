package repository

import (
	"context"
	"errors"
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

// create and update run one repository write in a transaction opened by the transaction manager,
// as a use case does.
func create(tm *GormTransactionManager, repo *SagaRepository, ctx context.Context, s *domain.SagaInstance) error {
	return tm.Run(ctx, func(ctx context.Context) error { return repo.Create(ctx, s, nil) })
}

func update(tm *GormTransactionManager, repo *SagaRepository, ctx context.Context, s *domain.SagaInstance) error {
	return tm.Run(ctx, func(ctx context.Context) error { return repo.Update(ctx, s, nil) })
}

// GAP-016: Create and Update write the acting user to audit.logged_actions, on the transaction
// the manager opens (its first statement sets the user).
func TestSagaRepository_AuditsTheActingUser(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(5)
	repo, tm := NewSagaRepository(db), NewTransactionManager(db)

	saga := auditedSaga()
	must(t, create(tm, repo, asUser("alice"), saga))
	saga.Status = domain.SagaStatusCompleted
	must(t, update(tm, repo, asUser("bob"), saga))

	wantUsers(t, sagaAuditUsers(t, db, "I"), "alice")
	wantUsers(t, sagaAuditUsers(t, db, "U"), "bob")
}

// Several repository calls in one Run, and a nested Run, share the outer transaction and its
// audit user. A nested Run whose function fails (and whose error the caller swallows) does not
// revert the user: there is no savepoint, so later writes of the same transaction stay attributed.
func TestTransactionManager_NestedRunKeepsTheOuterAuditUser(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo, tm := NewSagaRepository(db), NewTransactionManager(db)
	saga := auditedSaga()
	must(t, create(tm, repo, asUser("alice"), saga))

	boom := errors.New("boom")
	must(t, tm.Run(asUser("carol"), func(ctx context.Context) error {
		if err := tm.Run(ctx, func(context.Context) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("nested Run = %v, want the function's error", err)
		}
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
	repo, tm := NewSagaRepository(db), NewTransactionManager(db)
	saga := auditedSaga()
	must(t, create(tm, repo, context.Background(), saga))
	saga.Status = domain.SagaStatusTimedOut
	must(t, update(tm, repo, context.Background(), saga))

	wantUsers(t, sagaAuditUsers(t, db, "I"), "system.pocv")
	wantUsers(t, sagaAuditUsers(t, db, "U"), "system.pocv")
	if SystemUser != "system.pocv" {
		t.Errorf("SystemUser = %q", SystemUser)
	}
}

// RunAs attributes the transaction to the given user whatever user ctx carries (the outbox relay
// never acts as the user of an event it relays).
func TestTransactionManager_RunAsOverridesTheContextUser(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo, tm := NewSagaRepository(db), NewTransactionManager(db)
	must(t, tm.RunAs(asUser("alice"), SystemUser, func(ctx context.Context) error {
		return repo.Create(ctx, auditedSaga(), nil)
	}))
	wantUsers(t, sagaAuditUsers(t, db, "I"), "system.pocv")
}

// set_config(..., true) is transaction-local: it does not leak to the pooled connection, so a
// write outside the manager's transaction records the database role, not the last user.
func TestSagaRepository_AuditUserDoesNotLeakAcrossPooledConnections(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(1) // the very next statement reuses the connection the tx just released
	repo, tm := NewSagaRepository(db), NewTransactionManager(db)
	must(t, create(tm, repo, asUser("alice"), auditedSaga()))

	must(t, db.Exec(`UPDATE saga_instances SET current_step = current_step`).Error)
	wantUsers(t, sagaAuditUsers(t, db, "U"), "postgres")
}

func TestTransactionManager_FailsWhenTheAuditUserCannotBeSet(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	must(t, db.Exec(`CREATE FUNCTION public.set_config(text, text, boolean) RETURNS text
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no audit user'; END $$`).Error)
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(1)
	must(t, db.Exec(`SET search_path = public, pg_catalog`).Error)

	ran := false
	err = NewTransactionManager(db).Run(context.Background(), func(context.Context) error { ran = true; return nil })
	if err == nil || ran {
		t.Errorf("Run = %v (function ran: %v), want an error before the function runs", err, ran)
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
