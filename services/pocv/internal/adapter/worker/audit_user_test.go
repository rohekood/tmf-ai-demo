package worker

import (
	"context"
	"reflect"
	"testing"

	"tmf/services/pocv/internal/adapter/repository"
)

// GAP-016: the relay is a worker, so its status writes are audited as the system user. POCV's
// migrations only audit saga_instances, so the outbox is audited here with the real audit
// function to make the attribution observable.
func TestOutboxWorker_AuditsTheSystemUser(t *testing.T) {
	db := startPostgres(t)
	if err := db.Exec(`CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON outbox_events
		FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func()`).Error; err != nil {
		t.Fatal(err)
	}
	seedPending(t, db, 2)
	if err := db.Exec(`TRUNCATE audit.logged_actions`).Error; err != nil {
		t.Fatal(err)
	}

	NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error { return nil }}, "ex").
		processBatch(context.Background())

	var users []string
	if err := db.Raw(`SELECT user_name FROM audit.logged_actions
		WHERE table_name = 'outbox_events' AND action = 'U'`).Scan(&users).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{repository.SystemUser, repository.SystemUser}
	if !reflect.DeepEqual(users, want) {
		t.Errorf("audit users = %v, want %v", users, want)
	}
}

// A batch whose audit user cannot be set publishes nothing and rolls back.
func TestOutboxWorker_StopsWhenTheAuditUserCannotBeSet(t *testing.T) {
	db := startPostgres(t)
	events := seedPending(t, db, 1)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	// A set_config that raises, found before pg_catalog's on the search_path.
	if err := db.Exec(`CREATE FUNCTION public.set_config(text, text, boolean) RETURNS text
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no audit user'; END $$`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`SET search_path = public, pg_catalog`).Error; err != nil {
		t.Fatal(err)
	}

	called := false
	NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		called = true
		return nil
	}}, "ex").processBatch(context.Background())

	if called {
		t.Error("published although the audit user could not be set")
	}
	if got := statusOf(t, db, events[0].ID); got != repository.StatusPending {
		t.Errorf("status = %s, want PENDING", got)
	}
}
