package repository_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/adapter/repository"
	"tmf/services/account-payment/internal/core/domain"
)

const (
	migrationsDir = "../../infrastructure/postgres/migrations"
	outboxKeep    = 7 * 24 * time.Hour
	legalMonths   = 84
)

var (
	keysOnce sync.Once
	keys     *erasure.Keys
)

// testKeys are the public development keys (APP_ENV=test), loaded once: the loader warns each time.
func testKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	keysOnce.Do(func() {
		var err error
		keys, err = erasure.LoadConsumerKeys(func(k string) string {
			if k == erasure.EnvAppEnv {
				return "test"
			}
			return ""
		})
		require.NoError(t, err)
	})
	return keys
}

// failRow fails every statement that reads rows back (Raw(...).Scan) and touches needle.
func failRow(t *testing.T, db *gorm.DB, needle string) {
	t.Helper()
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fail:row:"+needle, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) {
			_ = tx.AddError(errInjected)
		}
	}))
}

func newEraser(t *testing.T, db *gorm.DB) *repository.Eraser {
	t.Helper()
	return repository.NewEraser(db, testKeys(t), outboxKeep, repository.FinancialYearEnd{})
}

func newRepo(t *testing.T, db *gorm.DB) interface {
	CreateAccount(context.Context, domain.Account) error
	CustomerErased(context.Context, string) (bool, error)
} {
	t.Helper()
	return repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
}

// seeded is a customer with a named account, two payments (one with free text and a token), audit
// rows written by the customer himself, and three outbox rows that name him or his account.
type seeded struct {
	customer string
	account  domain.Account
	payments []domain.Payment
	consent  domain.Consent
}

func seed(t *testing.T, db *gorm.DB, customer string) seeded {
	t.Helper()
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	acc, err := domain.NewAccount(customer, "Billing account of Ada King", "Ada's own account", t0)
	require.NoError(t, err)
	acc.NameDerived = true
	require.NoError(t, repo.CreateAccount(ctx, acc))
	s := seeded{customer: customer, account: acc}
	for i, key := range []string{"k1", "k2"} {
		req := domain.CaptureRequest{AccountID: acc.ID, IdempotencyKey: key + "-" + uuid.NewString(), Name: "Ada King card", Description: "visa ending 4242",
			PaymentMethodID: "tok_ada_" + customer, Currency: "EUR", AmountMinor: int64(1000 * (i + 1))}
		p, _, err := repo.SavePayment(ctx, domain.NewPayment(req, domain.GatewayResult{Approved: true, Reference: "gw-" + key}, t0))
		require.NoError(t, err)
		s.payments = append(s.payments, p)
	}
	s.consent, _, err = repo.SaveConsent(ctx, domain.NewConsent(uuid.NewString(), acc.ID, domain.ConsentRequest{
		PaymentMethodRef: "tok_ada_" + customer, TextVersion: "recurring-charge-v1", Channel: domain.ChannelWeb, OrderID: "order-ada"}, t0))
	require.NoError(t, err)
	headers := `{"X-User-ID":"` + customer + `"}`
	for _, row := range []struct {
		status  repository.OutboxEventStatus
		payload string
	}{
		{repository.StatusPending, `{"paymentId":"p1","customerId":"` + customer + `"}`},
		{repository.StatusPublished, `{"paymentId":"p2","billingAccountId":"` + acc.ID + `"}`},
		{repository.StatusFailed, `{"paymentId":"p3","customerId":"` + customer + `"}`},
	} {
		require.NoError(t, db.Create(&repository.OutboxEventModel{RoutingKey: rabbitmq.EvtPaymentRefunded,
			Payload: []byte(row.payload), Headers: []byte(headers), Status: row.status}).Error)
	}
	return s
}

type storedAccount struct {
	CustomerID, Name, Description, State string
	NameDerived                          bool
	ErasedAt                             *time.Time
}

func readAccount(t *testing.T, db *gorm.DB, id string) storedAccount {
	t.Helper()
	var a storedAccount
	require.NoError(t, db.Raw(`SELECT customer_id, name, description, state, name_derived, erased_at FROM billing_accounts WHERE id = ?`, id).Scan(&a).Error)
	return a
}

type storedPayment struct {
	PaymentMethodID, Name, Description, RequestHash, Status, GatewayReference string
	AmountMinor                                                               int64
	PaymentDate                                                               time.Time
}

func readConsent(t *testing.T, db *gorm.DB, id string) repository.ConsentTable {
	t.Helper()
	var c repository.ConsentTable
	require.NoError(t, db.First(&c, "id = ?", id).Error)
	return c
}

func readPayment(t *testing.T, db *gorm.DB, id string) storedPayment {
	t.Helper()
	var p storedPayment
	require.NoError(t, db.Raw(`SELECT payment_method_id, name, description, request_hash, status, gateway_reference, amount_minor, payment_date FROM payments WHERE id = ?`, id).Scan(&p).Error)
	return p
}

func confirmations(t *testing.T, db *gorm.DB, ref string) []erasure.Confirmation {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, db.Where("routing_key = ? AND payload->>'customerRef' = ?", erasure.ConfirmationRoutingKey, ref).Order("created_at, id").Find(&rows).Error)
	var out []erasure.Confirmation
	for _, r := range rows {
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal(r.Payload, &c))
		out = append(out, c)
	}
	return out
}

func TestEraseCustomerAnonymisesTheRecordsAndKeepsTheMoney(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	s := seed(t, db, customer)
	other := seed(t, db, "cust-"+uuid.NewString())
	otherAccount, otherPayment := readAccount(t, db, other.account.ID), readPayment(t, db, other.payments[0].ID)
	before := readPayment(t, db, s.payments[1].ID)

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	// The account is kept, closed, under a tombstone id of this run, with a neutral name.
	a := readAccount(t, db, s.account.ID)
	assert.True(t, erasure.IsTombstoneID(a.CustomerID), a.CustomerID)
	assert.Equal(t, "Erased billing account", a.Name)
	assert.Empty(t, a.Description)
	assert.Equal(t, domain.AccountClosed, a.State)
	assert.False(t, a.NameDerived, "a renamed customer's event must not rename it")
	assert.NotNil(t, a.ErasedAt)

	// The payments are kept as accounting records without the token, the text and the fingerprint.
	for _, p := range s.payments {
		got := readPayment(t, db, p.ID)
		assert.Equal(t, "erased", got.PaymentMethodID)
		assert.Empty(t, got.Name)
		assert.Empty(t, got.Description)
		assert.Len(t, got.RequestHash, 64)
		assert.NotEqual(t, p.RequestHash, got.RequestHash)
		assert.Equal(t, p.AmountMinor, got.AmountMinor)
		assert.Equal(t, p.Status, got.Status)
		assert.Equal(t, p.GatewayReference, got.GatewayReference)
		assert.True(t, p.PaymentDate.Equal(got.PaymentDate))
	}
	assert.NotEqual(t, before.RequestHash, readPayment(t, db, s.payments[1].ID).RequestHash)

	// The consent stays as the proof of the agreement, without the token.
	kept := readConsent(t, db, s.consent.ID)
	assert.Equal(t, "erased:"+s.consent.ID, kept.PaymentMethodRef)
	assert.Equal(t, "recurring-charge-v1", kept.TextVersion)
	assert.Equal(t, "order-ada", kept.OrderID)
	assert.Equal(t, domain.ChannelWeb, kept.Channel)
	assert.True(t, s.consent.GivenAt.Equal(kept.GivenAt))
	assert.Equal(t, "tok_ada_"+other.customer, readConsent(t, db, other.consent.ID).PaymentMethodRef, "another customer's consent is untouched")
	var consentLeak int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'recurring_payment_consents'
		AND coalesce(new_data, original_data)->>'id' = ? AND (original_data::text ~ 'tok_ada' OR new_data::text ~ 'tok_ada' OR user_name = ?)`,
		s.consent.ID, customer).Scan(&consentLeak).Error)
	assert.Zero(t, consentLeak, "the audit copies of the consent hold no token and no customer actor")
	var consentAudit int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'recurring_payment_consents'
		AND coalesce(new_data, original_data)->>'id' = ? AND coalesce(new_data, original_data)->>'redacted' = 'true'
		AND coalesce(new_data, original_data)->>'text_version' = 'recurring-charge-v1'`, s.consent.ID).Scan(&consentAudit).Error)
	assert.Positive(t, consentAudit, "what the consent proves stays in the audit trail")

	// Another customer is untouched.
	assert.Equal(t, otherAccount, readAccount(t, db, other.account.ID))
	assert.Equal(t, otherPayment, readPayment(t, db, other.payments[0].ID))

	// No audit copy of the customer, the token or the free text is left; the trail of the writes is.
	var leaked int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name IN ('billing_accounts', 'payments')
		AND coalesce(new_data, original_data)->>'id' IN (?, ?, ?)
		AND (original_data::text ~ '(Ada|tok_ada|visa|cust-)' OR new_data::text ~ '(Ada|tok_ada|visa|cust-)' OR query IS NOT NULL OR user_name = ?)`,
		s.account.ID, s.payments[0].ID, s.payments[1].ID, customer).Scan(&leaked).Error)
	assert.Zero(t, leaked)
	var redacted int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'payments'
		AND coalesce(new_data, original_data)->>'id' = ? AND coalesce(new_data, original_data)->>'redacted' = 'true'
		AND coalesce(new_data, original_data)->>'amount_minor' = '1000'`, s.payments[0].ID).Scan(&redacted).Error)
	assert.Positive(t, redacted, "the amounts stay in the audit trail")
	var actor int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'billing_accounts'
		AND coalesce(new_data, original_data)->>'id' = ? AND user_name LIKE 'erased-%'`, s.account.ID).Scan(&actor).Error)
	assert.Positive(t, actor, "the customer's own writes are attributed to the tombstone")

	// The outbox rows that name the customer or the account lose payload and headers; none is relayed.
	var rows []repository.OutboxEventModel
	require.NoError(t, db.Where("routing_key = ? AND payload->>'redacted' = 'true'", rabbitmq.EvtPaymentRefunded).Find(&rows).Error)
	statuses := map[repository.OutboxEventStatus]int{}
	for _, r := range rows {
		assert.Nil(t, r.Headers, "the acting user is gone")
		statuses[r.Status]++
	}
	assert.Equal(t, map[repository.OutboxEventStatus]int{repository.StatusDead: 2, repository.StatusPublished: 1}, statuses)
	var untouched int64
	require.NoError(t, db.Model(&repository.OutboxEventModel{}).Where("status = 'PENDING' AND payload->>'customerId' IN (?, ?)", other.customer, customer).Count(&untouched).Error)
	assert.EqualValues(t, 1, untouched, "only the other customer's pending row is left")

	// The tombstone and the confirmation, which carry the HMAC and never the id.
	ref := testKeys(t).CustomerRef(customer)
	var ledger bool
	require.NoError(t, db.Raw(erasure.LedgerCheckSQL, ref).Scan(&ledger).Error)
	assert.True(t, ledger)
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, "account-payment", got[0].Service)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.EqualValues(t, 1, got[0].Counts["billing_accounts"])
	assert.EqualValues(t, 2, got[0].Counts["payments"])
	assert.EqualValues(t, 1, got[0].Counts["recurring_payment_consents"])
	assert.Positive(t, got[0].Counts["audit.logged_actions"])
	assert.EqualValues(t, 3, got[0].Counts["outbox_events"])
	var raw, status string
	var headers []byte
	require.NoError(t, db.Raw(`SELECT payload::text, status, headers FROM outbox_events WHERE routing_key = ? AND payload->>'customerRef' = ?`,
		erasure.ConfirmationRoutingKey, ref).Row().Scan(&raw, &status, &headers))
	assert.NotContains(t, raw, customer)
	assert.Equal(t, "PENDING", status, "the relay publishes it")
	assert.NotContains(t, string(headers), customer)
}

func TestEraseCustomerIsIdempotentAndConfirmsAgain(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	s := seed(t, db, customer)
	eraser := newEraser(t, db)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-1")
	require.NoError(t, eraser.EraseCustomer(ctx, customer))
	first := readAccount(t, db, s.account.ID)
	firstPayment := readPayment(t, db, s.payments[0].ID)

	require.NoError(t, eraser.EraseCustomer(ctx, customer))

	assert.Equal(t, first, readAccount(t, db, s.account.ID), "a rerun does not mint a second tombstone id")
	assert.Equal(t, firstPayment, readPayment(t, db, s.payments[0].ID))
	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 2)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.Equal(t, erasure.OutcomeNothingFound, got[1].Outcome)
	var headers string
	require.NoError(t, db.Raw(`SELECT headers::text FROM outbox_events WHERE routing_key = ? AND payload->>'customerRef' = ? ORDER BY created_at DESC LIMIT 1`,
		erasure.ConfirmationRoutingKey, testKeys(t).CustomerRef(customer)).Scan(&headers).Error)
	assert.JSONEq(t, `{"X-Correlation-ID":"corr-1"}`, headers)
}

func TestEraseUnknownCustomerIsNothingFound(t *testing.T) {
	db := setupDB(t)
	customer := "never-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, got[0].Outcome)
	erased, err := newRepo(t, db).CustomerErased(context.Background(), customer)
	require.NoError(t, err)
	assert.True(t, erased, "even an unknown customer is in the ledger: its late events write nothing")
}

// An account stored under one form of a uuid is found by the event in the other form.
func TestEraseFindsTheAccountWhateverFormOfTheIdWasStored(t *testing.T) {
	for name, tc := range map[string]struct{ stored, event string }{
		"stored upper, event canonical": {"0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"},
		"stored canonical, event upper": {"1a1b2c3d-0000-4000-8000-abcdef012345", "1A1B2C3D-0000-4000-8000-ABCDEF012345"},
		"event with spaces":             {"2a1b2c3d-0000-4000-8000-abcdef012345", " 2a1b2c3d-0000-4000-8000-abcdef012345 "},
	} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			s := seed(t, db, tc.stored)
			require.NoError(t, db.Exec("DELETE FROM erased_customers WHERE customer_ref = ?", testKeys(t).CustomerRef(tc.stored)).Error)
			require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), tc.event))
			assert.True(t, erasure.IsTombstoneID(readAccount(t, db, s.account.ID).CustomerID))
			var leaked int64
			require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'billing_accounts'
				AND (original_data->>'customer_id' ILIKE ? OR new_data->>'customer_id' ILIKE ? OR user_name ILIKE ?)`, tc.stored, tc.stored, tc.stored).Scan(&leaked).Error)
			assert.Zero(t, leaked)
		})
	}
}

func TestACreatedAccountOfAnErasedCustomerIsRefused(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	repo := newRepo(t, db)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	erased, err := repo.CustomerErased(context.Background(), customer)
	require.NoError(t, err)
	assert.True(t, erased)
	acc, err := domain.NewAccount(customer, "", "", t0)
	require.NoError(t, err)
	assert.ErrorIs(t, repo.CreateAccount(context.Background(), acc), domain.ErrCustomerErased)
	var n int64
	require.NoError(t, db.Model(&repository.AccountTable{}).Where("id = ?", acc.ID).Count(&n).Error)
	assert.Zero(t, n)

	other, err := domain.NewAccount("cust-"+uuid.NewString(), "", "", t0)
	require.NoError(t, err)
	require.NoError(t, repo.CreateAccount(context.Background(), other), "another customer is not affected")
	erased, err = repo.CustomerErased(context.Background(), other.CustomerID)
	require.NoError(t, err)
	assert.False(t, erased)
}

func TestWithoutKeysTheRepositoryChecksNoLedger(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	erased, err := repo.CustomerErased(context.Background(), "anyone")
	require.NoError(t, err)
	assert.False(t, erased)
}

// A create racing the erase of its customer either commits first (and the erase anonymises it) or
// sees the ledger: no account ever carries the customer's id after the erase.
func TestACreateRacingTheEraseNeverLeavesAnAccountOfTheCustomer(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	eraser := newEraser(t, db)
	for range 15 {
		customer := "race-" + uuid.NewString()
		acc, err := domain.NewAccount(customer, "", "", t0)
		require.NoError(t, err)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = repo.CreateAccount(context.Background(), acc) }()
		go func() { defer wg.Done(); assert.NoError(t, eraser.EraseCustomer(context.Background(), customer)) }()
		wg.Wait()
		var n int64
		require.NoError(t, db.Model(&repository.AccountTable{}).Where("customer_id = ?", customer).Count(&n).Error)
		require.Zero(t, n, "the account of an erased customer must not keep its id")
	}
}

func TestEraseKeepsEveryConsentOfAnAccountWithSeveralMethods(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	s := seed(t, db, customer)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	ctx := context.Background()
	save := func(ref, order string) domain.Consent {
		c, _, err := repo.SaveConsent(ctx, domain.NewConsent(uuid.NewString(), s.account.ID, domain.ConsentRequest{
			PaymentMethodRef: ref, TextVersion: "recurring-charge-v1", Channel: domain.ChannelWeb, OrderID: order}, t0))
		require.NoError(t, err)
		return c
	}
	// Two cards, one text version, no order: standing side by side until the tokens are replaced.
	first, second := save("tok_first_"+customer, ""), save("tok_second_"+customer, "")
	third := save("tok_first_"+customer, "") // the first card again: the same consent, not a new row
	require.Equal(t, first.ID, third.ID)
	withdrawn := save("tok_third_"+customer, "")
	ok, err := repo.WithdrawConsent(ctx, withdrawn.ID, t0)
	require.NoError(t, err)
	require.True(t, ok)
	withdrawnAgain := save("tok_third_"+customer, "") // a withdrawn card may be agreed again
	require.NotEqual(t, withdrawn.ID, withdrawnAgain.ID)

	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))

	ids := []string{s.consent.ID, first.ID, second.ID, withdrawn.ID, withdrawnAgain.ID}
	seen := map[string]bool{}
	for _, id := range ids {
		got := readConsent(t, db, id)
		assert.Equal(t, "erased:"+id, got.PaymentMethodRef, "each proof row stays, without its token")
		assert.Equal(t, "recurring-charge-v1", got.TextVersion)
		seen[got.PaymentMethodRef] = true
	}
	assert.Len(t, seen, len(ids))
	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer), "erasing again changes nothing")
	assert.Equal(t, "erased:"+first.ID, readConsent(t, db, first.ID).PaymentMethodRef)
}

func TestEraseRollsBackEverythingWhenAStatementFails(t *testing.T) {
	for name, fail := range map[string]func(*testing.T, *gorm.DB){
		"identity":       func(t *testing.T, db *gorm.DB) { failWhen(t, db, "raw", "set_config") },
		"customer lock":  func(t *testing.T, db *gorm.DB) { failWhen(t, db, "raw", "pg_advisory_xact_lock") },
		"outbox headers": func(t *testing.T, db *gorm.DB) { failWhen(t, db, "raw", "SET headers = NULL") },
		"outbox payload": func(t *testing.T, db *gorm.DB) { failWhen(t, db, "raw", `'{"redacted": true}'`) },
		"account lookup": func(t *testing.T, db *gorm.DB) { failRow(t, db, "lower(customer_id)") },
		"payments":       func(t *testing.T, db *gorm.DB) { failWhen(t, db, "raw", "UPDATE payments SET payment_method_id") },
		"consents": func(t *testing.T, db *gorm.DB) {
			failWhen(t, db, "raw", "UPDATE recurring_payment_consents SET payment_method_ref")
		},
		"accounts":     func(t *testing.T, db *gorm.DB) { failWhen(t, db, "raw", "UPDATE billing_accounts SET customer_id") },
		"audit":        func(t *testing.T, db *gorm.DB) { failRow(t, db, "audit.redact_subject") },
		"ledger":       func(t *testing.T, db *gorm.DB) { failWhen(t, db, "raw", "INSERT INTO erased_customers") },
		"confirmation": func(t *testing.T, db *gorm.DB) { failWhen(t, db, "create", "outbox_events") },
	} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			customer := "cust-" + uuid.NewString()
			s := seed(t, db, customer)
			fail(t, db)

			err := newEraser(t, db).EraseCustomer(context.Background(), customer)

			require.ErrorIs(t, err, errInjected)
			assert.Equal(t, customer, readAccount(t, db, s.account.ID).CustomerID, "nothing is half erased")
			assert.NotEqual(t, "erased", readPayment(t, db, s.payments[0].ID).PaymentMethodID)
			assert.NotEqual(t, "erased", readConsent(t, db, s.consent.ID).PaymentMethodRef)
			var ledger bool
			require.NoError(t, db.Raw(erasure.LedgerCheckSQL, testKeys(t).CustomerRef(customer)).Scan(&ledger).Error)
			assert.False(t, ledger)
			assert.Empty(t, confirmations(t, db, testKeys(t).CustomerRef(customer)))
		})
	}
}

func TestCreateAccountReportsAFailedLedgerCheck(t *testing.T) {
	for name, needle := range map[string]string{"lock": "pg_advisory_xact_lock", "ledger": "FROM erased_customers"} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			if name == "lock" {
				failWhen(t, db, "raw", needle)
			} else {
				failRow(t, db, needle)
			}
			acc, err := domain.NewAccount("cust-"+uuid.NewString(), "", "", t0)
			require.NoError(t, err)
			assert.ErrorIs(t, newRepo(t, db).CreateAccount(context.Background(), acc), errInjected)
		})
	}
	t.Run("read of the ledger", func(t *testing.T) {
		db := setupDB(t)
		failRow(t, db, "FROM erased_customers")
		_, err := newRepo(t, db).CustomerErased(context.Background(), "someone")
		assert.ErrorIs(t, err, errInjected)
	})
}

// ageAccount makes the account and its payments (in the order they were seeded) old, as the
// retention job sees them.
func ageAccount(t *testing.T, db *gorm.DB, s seeded, created time.Time, paid ...time.Time) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE billing_accounts SET created_at = ? WHERE id = ?`, created, s.account.ID).Error)
	require.Len(t, paid, len(s.payments))
	for i, p := range s.payments {
		require.NoError(t, db.Exec(`UPDATE payments SET payment_date = ? WHERE id = ?`, paid[i], p.ID).Error)
	}
}

func exists(t *testing.T, db *gorm.DB, table, id string) bool {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw("SELECT count(*) FROM "+table+" WHERE id = ?", id).Scan(&n).Error)
	return n == 1
}

// A payment goes when the calendar year of its date ended 7 years ago; an anonymised account goes
// once it has no payment left; what belongs to a customer that exists is never deleted.
func TestPurgeErasedDeletesOnlyWhatTheLegalPeriodNoLongerCovers(t *testing.T) {
	db := setupDB(t)
	eraser := newEraser(t, db)
	now := time.Now().UTC()
	oldYear := now.AddDate(-9, 0, 0)                               // its year ended more than 7 years ago
	recent := now.AddDate(-6, 0, 0)                                // its year ends less than 7 years ago
	edge := time.Date(now.Year()-7, 12, 31, 23, 0, 0, 0, time.UTC) // year ends in 7 years' time less a day: still kept

	allOld := seed(t, db, "cust-"+uuid.NewString())
	mixed := seed(t, db, "cust-"+uuid.NewString())
	live := seed(t, db, "cust-"+uuid.NewString())
	young := seed(t, db, "cust-"+uuid.NewString())
	for _, s := range []seeded{allOld, mixed, young} {
		require.NoError(t, eraser.EraseCustomer(context.Background(), s.customer))
	}
	ageAccount(t, db, allOld, oldYear, oldYear, oldYear)
	ageAccount(t, db, mixed, oldYear, oldYear, recent)
	ageAccount(t, db, live, oldYear, oldYear, oldYear)
	ageAccount(t, db, young, recent, edge, edge)

	res, err := eraser.PurgeErased(context.Background(), legalMonths)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.Payments, int64(3))
	assert.GreaterOrEqual(t, res.Accounts, int64(1))

	assert.False(t, exists(t, db, "billing_accounts", allOld.account.ID))
	assert.False(t, exists(t, db, "recurring_payment_consents", allOld.consent.ID), "the consent goes with its account")
	assert.True(t, exists(t, db, "recurring_payment_consents", mixed.consent.ID), "the account is kept for a payment, and so is the proof")
	assert.True(t, exists(t, db, "recurring_payment_consents", live.consent.ID))
	for _, p := range allOld.payments {
		assert.False(t, exists(t, db, "payments", p.ID))
	}
	assert.True(t, exists(t, db, "billing_accounts", mixed.account.ID), "a payment is left")
	assert.False(t, exists(t, db, "payments", mixed.payments[0].ID))
	assert.True(t, exists(t, db, "payments", mixed.payments[1].ID))
	assert.True(t, exists(t, db, "billing_accounts", live.account.ID), "a customer that exists keeps everything, however old")
	for _, p := range live.payments {
		assert.True(t, exists(t, db, "payments", p.ID))
	}
	assert.True(t, exists(t, db, "billing_accounts", young.account.ID))
	for _, p := range young.payments {
		assert.True(t, exists(t, db, "payments", p.ID))
	}

	// What the delete copied into the audit trail is anonymised already, and it is the system's.
	var leaked int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND table_name IN ('payments', 'billing_accounts')
		AND coalesce(original_data->>'id', '') IN (?, ?, ?) AND (original_data::text ~ '(Ada|tok_ada|visa|cust-)' OR user_name NOT LIKE 'system.%')`,
		allOld.account.ID, allOld.payments[0].ID, allOld.payments[1].ID).Scan(&leaked).Error)
	assert.Zero(t, leaked)

	again, err := eraser.PurgeErased(context.Background(), legalMonths)
	require.NoError(t, err)
	assert.Zero(t, again.Payments+again.Accounts, "idempotent")
}

func TestPurgeErasedReportsFailures(t *testing.T) {
	for name, kind := range map[string]string{"identity": "set_config", "payments": "DELETE FROM payments", "accounts": "DELETE FROM billing_accounts"} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, "raw", kind)
			_, err := newEraser(t, db).PurgeErased(context.Background(), legalMonths)
			assert.ErrorIs(t, err, errInjected)
		})
	}
}

// The migrations are the kit's templates, rendered once with this service's whitelist.
func TestTheMigrationsAreTheKitsTemplates(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(migrationsDir, name))
		require.NoError(t, err)
		return string(b)
	}
	up, down := erasure.LedgerMigration()
	assert.Equal(t, up, read("000008_erased_customers.up.sql"))
	lossy := read("000008_erased_customers.down.sql")
	assert.True(t, strings.HasPrefix(lossy, "-- LOSSY:"), "a down file that drops data says so (MIGRATIONS.md s.4)")
	assert.Equal(t, down, lossy[strings.Index(lossy, "\n")+1:])
	auditUp9, auditDown, err := erasure.AuditRedactMigration(auditRedactConfigV9())
	require.NoError(t, err)
	assert.Equal(t, auditUp9, read("000009_audit_redact_subject.up.sql"))
	assert.Equal(t, auditDown, read("000009_audit_redact_subject.down.sql"))
	auditUp, _, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, auditUp, read("000012_audit_redact_consents.up.sql"), "the consents table joins the whitelist in its own migration")
	assert.Equal(t, auditUp9, read("000012_audit_redact_consents.down.sql"), "rolling back restores the earlier whitelist")
	assert.Contains(t, auditUp, "PseudonymiseActor is on", "the customer's own writes carry the customer id as the actor")
	for _, f := range []string{"000010_billing_account_erased_at.up.sql", "000010_billing_account_erased_at.down.sql"} {
		assert.Contains(t, read(f), "SET LOCAL lock_timeout", "DDL on a live table fails fast (MIGRATIONS.md s.3)")
	}
	assert.True(t, strings.HasPrefix(read("000010_billing_account_erased_at.down.sql"), "-- LOSSY:"))
	for _, f := range []string{"000011_recurring_payment_consents.up.sql", "000011_recurring_payment_consents.down.sql"} {
		assert.Contains(t, read(f), "SET LOCAL lock_timeout", "DDL on a live schema fails fast (MIGRATIONS.md s.3)")
	}
	assert.True(t, strings.HasPrefix(read("000011_recurring_payment_consents.down.sql"), "-- LOSSY:"))
}

// auditRedactConfigV9 is the whitelist migration 000009 was rendered from (before the consents table).
func auditRedactConfigV9() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{
			{Name: "billing_accounts", Keep: []string{"id", "state", "name_derived", "created_at", "updated_at", "erased_at"}},
			{Name: "payments", IDKeys: []string{"account_id"}, Keep: []string{"id", "idempotency_key", "currency", "amount_minor", "status",
				"gateway_reference", "decline_reason", "payment_date", "voided_at", "refunded_at", "refund_reference", "bill_id", "created_at", "updated_at"}},
		},
	}
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted row keeps.
// A payment's and a consent's audit rows are found by the account id (the tables have no customer id).
func auditRedactConfig() erasure.AuditRedactConfig {
	cfg := auditRedactConfigV9()
	cfg.Tables = append(cfg.Tables, erasure.AuditTable{Name: "recurring_payment_consents", IDKeys: []string{"account_id"},
		Keep: []string{"id", "text_version", "channel", "order_id", "given_at", "withdrawn_at", "created_at", "updated_at"}})
	return cfg
}

// The whitelists keep every column except the personal ones: a column added later must be decided
// here, not leak into a redacted audit row by default.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := setupDB(t)
	up, err := os.ReadFile(filepath.Join(migrationsDir, "000012_audit_redact_consents.up.sql"))
	require.NoError(t, err)
	start := strings.Index(string(up), "$cfg$") + len("$cfg$")
	end := strings.Index(string(up)[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep   []string `json:"keep"`
		IDKeys []string `json:"id_keys"`
	}
	require.NoError(t, json.Unmarshal(up[start:end], &cfg))
	dropped := map[string]map[string]bool{
		"billing_accounts":           {"name": true, "description": true},
		"payments":                   {"name": true, "description": true, "payment_method_id": true, "request_hash": true},
		"recurring_payment_consents": {"payment_method_ref": true},
	}
	for table, personal := range dropped {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = ? AND table_schema = 'public' ORDER BY ordinal_position`, table).Scan(&cols).Error)
		kept := map[string]bool{}
		for _, k := range append(append([]string{}, cfg[table].Keep...), cfg[table].IDKeys...) {
			kept[k] = true
		}
		for _, c := range cols {
			if c == "customer_id" || (table != "billing_accounts" && c == "account_id") {
				assert.True(t, kept[c], "the id key is kept, as the tombstone")
				continue
			}
			assert.Equal(t, !personal[c], kept[c], "%s.%s: kept in a redacted audit row must be decided", table, c)
		}
	}
}

// An id the contract refuses (blank, over 255 characters; the handler never passes one) writes
// nothing: not the ledger row either, and the confirmation is where an over-long one is caught.
func TestEraseRefusesAnIdTheContractRefuses(t *testing.T) {
	for name, id := range map[string]string{"blank": "  ", "too long": strings.Repeat("x", 256)} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			require.Error(t, newEraser(t, db).EraseCustomer(context.Background(), id))
			var n int64
			require.NoError(t, db.Raw(`SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(strings.TrimSpace(id))).Scan(&n).Error)
			assert.Zero(t, n)
		})
	}
}
