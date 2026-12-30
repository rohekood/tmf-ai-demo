package publisher_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/publisher"
	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/usecase"
)

func bill() domain.Bill {
	return domain.Bill{
		ID: uuid.NewString(), BillingAccountID: "cust-1", Period: "2026-12", Currency: "EUR",
		Net: 1000, Tax: 200, Gross: 1200, Prepaid: 905, State: domain.StateNew,
		BillDate: time.Date(2026, 12, 25, 10, 0, 0, 0, time.FixedZone("x", 3600)),
	}
}

func TestPublishBillIssued_WritesOneOutboxRowOnTheTransactionWithUserAndCorrelation(t *testing.T) {
	db := newDB(t)
	tm := repository.NewTransactionManager(db)
	b := bill()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")

	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		return publisher.NewOutboxPublisher().PublishBillIssued(ctx, b)
	}))

	var rows []repository.OutboxEventModel
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "evt.bill.issued", rows[0].RoutingKey)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"billId":"`+b.ID+`","billingAccountId":"cust-1","customerId":"cust-1","period":"2026-12",
		"currency":"EUR","gross":"12.00","amountDue":"2.95","creditBalance":"0.00","billDate":"2026-12-25T09:00:00Z"}`, string(rows[0].Payload))
}

func TestPublishBillIssued_WithoutUserOrCorrelationStoresNoHeaders(t *testing.T) {
	db := newDB(t)
	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		return publisher.NewOutboxPublisher().PublishBillIssued(ctx, bill())
	}))
	var row repository.OutboxEventModel
	require.NoError(t, db.First(&row).Error)
	assert.JSONEq(t, `{}`, string(row.Headers))
}

func TestPublishBillIssued_OutsideATransactionIsRefused(t *testing.T) {
	err := publisher.NewOutboxPublisher().PublishBillIssued(context.Background(), bill())
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

func TestPublishBillIssued_ARolledBackTransactionLeavesNoEvent(t *testing.T) {
	db := newDB(t)
	err := repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		require.NoError(t, publisher.NewOutboxPublisher().PublishBillIssued(ctx, bill()))
		return assert.AnError
	})
	require.ErrorIs(t, err, assert.AnError)
	var n int64
	require.NoError(t, db.Model(&repository.OutboxEventModel{}).Count(&n).Error)
	assert.Zero(t, n)
}

type charges struct{ list []domain.RatedCharge }

func (c charges) Charges(context.Context, string) ([]domain.RatedCharge, error) { return c.list, nil }

// payments is the customer's checkout payment of order o1 (saga s1), paid in full.
type payments struct{}

func (payments) Payments(context.Context, string) ([]domain.Payment, error) {
	return []domain.Payment{{ID: "6f1c1d1e-0000-4000-8000-000000000001", CorrelatorID: "s1", Status: domain.PaymentDone, Currency: "EUR", Amount: 1200}}, nil
}

// The whole path with the real repository: a bill run announces each bill it makes once, in the
// transaction of the bill, and a re-run of the period announces nothing.
func TestRunBill_AnnouncesEachNewBillExactlyOnce(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	rated := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	tm := repository.NewTransactionManager(db)
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error { return repo.RecordOrder(ctx, "cust-1", "o1", "s1") }))
	uc := usecase.New(repo, tm, charges{list: []domain.RatedCharge{
		{ID: uuid.NewString(), Type: domain.TypeRecurring, Date: rated, Currency: "EUR", Net: "10.00", Tax: "2.00", Gross: "12.00", TaxRate: "0.2", Quantity: "1", OrderID: "o1"},
		{ID: uuid.NewString(), Type: domain.TypeOneTime, Date: rated, Currency: "USD", Net: "5.00", Tax: "1.00", Gross: "6.00", TaxRate: "0.2", Quantity: "1"},
	}}, payments{}, publisher.NewOutboxPublisher())

	first, err := uc.RunBill(context.Background(), "cust-1", "")
	require.NoError(t, err)
	require.Equal(t, domain.RunCreated, first.State)
	require.Len(t, first.Bills, 2)
	again, err := uc.RunBill(context.Background(), "cust-1", first.Period)
	require.NoError(t, err)
	require.Equal(t, domain.RunAlreadyBilled, again.State)

	var rows []repository.OutboxEventModel
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 2, "one event per bill, none for the re-run")
	ids := map[string]bool{}
	for _, r := range rows {
		assert.Equal(t, "evt.bill.issued", r.RoutingKey)
		ids[gjsonBillID(t, r.Payload)] = true
	}
	assert.Equal(t, map[string]bool{first.Bills[0].ID: true, first.Bills[1].ID: true}, ids)
}

func gjsonBillID(t *testing.T, payload []byte) string {
	t.Helper()
	var p struct {
		BillID string `json:"billId"`
	}
	require.NoError(t, json.Unmarshal(payload, &p))
	return p.BillID
}

// The payload is what docs/interfaces/billing-invoicing.json documents: the same fields, and the
// document names the publisher and the consumer.
func TestBillIssuedPayloadMatchesTheInterfaceDocument(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "billing-invoicing.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))
	doc, ok := iface[rabbitmq.EvtBillIssued]
	require.True(t, ok)

	db := newDB(t)
	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		return publisher.NewOutboxPublisher().PublishBillIssued(ctx, bill())
	}))
	var row repository.OutboxEventModel
	require.NoError(t, db.First(&row).Error)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(row.Payload, &fields))

	documented := make([]string, 0, len(doc.Payload))
	for k := range doc.Payload {
		documented = append(documented, k)
	}
	published := make([]string, 0, len(fields))
	for k := range fields {
		published = append(published, k)
	}
	assert.ElementsMatch(t, documented, published)
	assert.Contains(t, doc.Description, "services/billing-invoicing")
	assert.Contains(t, doc.Description, "services/customer-engagement")
}

// The consumers read the amounts as non-negative decimals: a bill whose credits outweigh its
// charges announces 0.00 and what it owes the customer as the credit balance.
func TestPublishBillIssued_ANegativeBillAnnouncesACreditBalance(t *testing.T) {
	for name, c := range map[string]struct {
		gross, prepaid                 int64
		wantGross, wantDue, wantCredit string
	}{
		"credit only":               {-7740, 0, "0.00", "0.00", "77.40"},
		"credits above the charges": {4258, 11998, "42.58", "0.00", "77.40"},
		"an ordinary bill":          {1200, 905, "12.00", "2.95", "0.00"},
	} {
		db := newDB(t)
		b := bill()
		b.Gross, b.Prepaid = c.gross, c.prepaid
		b.Net, b.Tax = c.gross, 0
		require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			return publisher.NewOutboxPublisher().PublishBillIssued(ctx, b)
		}), name)
		var row repository.OutboxEventModel
		require.NoError(t, db.First(&row).Error)
		var payload map[string]string
		require.NoError(t, json.Unmarshal(row.Payload, &payload))
		assert.Equal(t, c.wantGross, payload["gross"], name)
		assert.Equal(t, c.wantDue, payload["amountDue"], name)
		assert.Equal(t, c.wantCredit, payload["creditBalance"], name)
	}
}
