package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/publisher"
	"tmf/services/rating/internal/adapter/repository"
	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
	"tmf/services/rating/internal/usecase"
)

const orderItems = `[{"id":"i1","offeringId":"o","quantity":2,"itemPrice":[
	{"priceType":"recurring","unitPrice":10,"currency":"EUR","taxRate":0.2},
	{"priceType":"oneTime","unitPrice":5,"currency":"EUR","taxRate":0.2,"netAmount":10,"taxAmount":2}]}]`

func orderCharge() domain.Charge {
	return domain.Charge{
		ID: uuid.NewString(), CustomerID: "cust-1", OrderID: "6f1c1d1e-0000-4000-8000-000000000002", ItemKey: "i1",
		OfferingID: "off-1", Type: domain.TypeRecurring, Quantity: 2, UnitAmount: 1000, Net: 2000, TaxRate: "0.2000",
		Tax: 400, Gross: 2400, Currency: "EUR", RatedAt: time.Date(2026, 12, 25, 10, 0, 0, 0, time.FixedZone("x", 3600)),
	}
}

func usageCharge() domain.Charge {
	return domain.Charge{
		ID: uuid.NewString(), CustomerID: "cust-1", OfferingID: "off-1", Type: domain.TypeUsage, Quantity: 500, UnitAmount: 1,
		Net: 5, TaxRate: "0.2000", Tax: 1, Gross: 6, Currency: "EUR", UsageID: "u-1", UsageType: "data",
		UsageDate: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC), RatedAt: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
	}
}

func TestPublishChargeCreated_WritesOneOutboxRowOnTheTransactionWithUserAndCorrelation(t *testing.T) {
	db := newDB(t)
	tm := repository.NewTransactionManager(db)
	c := orderCharge()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")

	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		return publisher.NewOutboxPublisher().PublishChargeCreated(ctx, c)
	}))

	var rows []repository.OutboxEventModel
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "evt.billing.charge.created", rows[0].RoutingKey)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"appliedCustomerBillingRate":{"id":"`+c.ID+`",
		"href":"/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate/`+c.ID+`","@type":"AppliedCustomerBillingRate",
		"type":"recurring","date":"2026-12-25T09:00:00Z","isBilled":false,"description":"order `+c.OrderID+` item i1",
		"taxExcludedAmount":{"unit":"EUR","value":20.00},"taxIncludedAmount":{"unit":"EUR","value":24.00},
		"appliedTax":[{"taxRate":0.2000,"taxAmount":{"unit":"EUR","value":4.00}}],
		"billingAccount":{"id":"cust-1","@referredType":"BillingAccount"},
		"characteristic":[{"name":"orderId","value":"`+c.OrderID+`"},{"name":"itemId","value":"i1"},
		{"name":"offeringId","value":"off-1"},{"name":"quantity","value":"2"}]}}`, string(rows[0].Payload))
}

func TestPublishChargeCreated_AUsageChargeNamesTheUsageRecordNotTheOrder(t *testing.T) {
	db := newDB(t)
	c := usageCharge()
	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		return publisher.NewOutboxPublisher().PublishChargeCreated(ctx, c)
	}))
	var row repository.OutboxEventModel
	require.NoError(t, db.First(&row).Error)
	assert.JSONEq(t, `{"appliedCustomerBillingRate":{"id":"`+c.ID+`",
		"href":"/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate/`+c.ID+`","@type":"AppliedCustomerBillingRate",
		"type":"usage","date":"2026-12-25T10:00:00Z","isBilled":false,"description":"usage u-1",
		"taxExcludedAmount":{"unit":"EUR","value":0.05},"taxIncludedAmount":{"unit":"EUR","value":0.06},
		"appliedTax":[{"taxRate":0.2000,"taxAmount":{"unit":"EUR","value":0.01}}],
		"billingAccount":{"id":"cust-1","@referredType":"BillingAccount"},
		"characteristic":[{"name":"usageId","value":"u-1"},{"name":"usageType","value":"data"},
		{"name":"usageDate","value":"2026-12-25T09:00:00Z"},{"name":"offeringId","value":"off-1"},{"name":"quantity","value":"500"}]}}`, string(row.Payload))
	assert.JSONEq(t, `{}`, string(row.Headers), "no user or correlation id: none stored")
}

func TestPublishChargeCreated_OutsideATransactionIsRefused(t *testing.T) {
	err := publisher.NewOutboxPublisher().PublishChargeCreated(context.Background(), orderCharge())
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

func TestPublishChargeCreated_ARolledBackTransactionLeavesNoEvent(t *testing.T) {
	db := newDB(t)
	err := repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		require.NoError(t, publisher.NewOutboxPublisher().PublishChargeCreated(ctx, orderCharge()))
		return assert.AnError
	})
	require.ErrorIs(t, err, assert.AnError)
	assert.Zero(t, count(t, db, &repository.OutboxEventModel{}))
}

func count(t *testing.T, db *gorm.DB, model any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(model).Count(&n).Error)
	return n
}

func newService(db *gorm.DB, pub ports.EventPublisher, pricer ports.UsagePricer) *usecase.Service {
	return usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), pricer, pub)
}

func orderEvent() domain.OrderEvent {
	return domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "cust-1", Items: []byte(orderItems)}
}

func eventChargeIDs(t *testing.T, db *gorm.DB) map[string]bool {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, db.Find(&rows).Error)
	ids := map[string]bool{}
	for _, r := range rows {
		assert.Equal(t, "evt.billing.charge.created", r.RoutingKey)
		var p struct {
			Rate struct {
				ID string `json:"id"`
			} `json:"appliedCustomerBillingRate"`
		}
		require.NoError(t, json.Unmarshal(r.Payload, &p))
		ids[p.Rate.ID] = true
	}
	return ids
}

// The whole path with the real repository: an order announces each charge it stores once, in the
// transaction of the charge, and a redelivery of the order announces nothing.
func TestRateOrder_AnnouncesEachStoredChargeExactlyOnce(t *testing.T) {
	db := newDB(t)
	svc := newService(db, publisher.NewOutboxPublisher(), nil)
	e := orderEvent()

	require.NoError(t, svc.RateOrder(context.Background(), e))
	var stored []repository.ChargeModel
	require.NoError(t, db.Find(&stored).Error)
	require.Len(t, stored, 2)
	assert.Equal(t, map[string]bool{stored[0].ID: true, stored[1].ID: true}, eventChargeIDs(t, db), "one event per stored charge")

	require.NoError(t, svc.RateOrder(context.Background(), e))
	require.NoError(t, svc.RateOrder(context.Background(), e))
	assert.EqualValues(t, 2, count(t, db, &repository.OutboxEventModel{}), "a redelivery stores and announces nothing")
	assert.EqualValues(t, 2, count(t, db, &repository.ChargeModel{}))
}

// failOn lets the first n announcements through to the outbox and fails the next one.
type failOn struct {
	inner ports.EventPublisher
	n     int
}

func (f *failOn) PublishChargeCreated(ctx context.Context, c domain.Charge) error {
	if f.n == 0 {
		return errors.New("outbox down")
	}
	f.n--
	return f.inner.PublishChargeCreated(ctx, c)
}

// The charges and their outbox rows commit or roll back together: when the second announcement
// fails, the first outbox row and both charges are gone, and a retry stores and announces them all.
func TestRateOrder_ChargesAndOutboxRowsRollBackTogether(t *testing.T) {
	db := newDB(t)
	e := orderEvent()
	failing := newService(db, &failOn{inner: publisher.NewOutboxPublisher(), n: 1}, nil)
	require.Error(t, failing.RateOrder(context.Background(), e))
	assert.Zero(t, count(t, db, &repository.ChargeModel{}), "no charge without its announcement")
	assert.Zero(t, count(t, db, &repository.OutboxEventModel{}), "no announcement without its charge")

	require.NoError(t, newService(db, publisher.NewOutboxPublisher(), nil).RateOrder(context.Background(), e))
	assert.EqualValues(t, 2, count(t, db, &repository.ChargeModel{}))
	assert.EqualValues(t, 2, count(t, db, &repository.OutboxEventModel{}))
}

// The other direction: when the charge insert fails after an announcement was written, the
// announcement rolls back with it.
type insertFails struct {
	ports.Repository
	pub ports.EventPublisher
}

func (r insertFails) CreateCharges(ctx context.Context, cs []domain.Charge) ([]domain.Charge, error) {
	in, err := r.Repository.CreateCharges(ctx, cs)
	if err != nil {
		return nil, err
	}
	if err := r.pub.PublishChargeCreated(ctx, in[0]); err != nil {
		return nil, err
	}
	return nil, errors.New("insert failed after the announcement")
}

func TestRateOrder_AnAnnouncementRollsBackWithAFailedInsert(t *testing.T) {
	db := newDB(t)
	svc := usecase.New(insertFails{Repository: repository.NewRepo(db), pub: publisher.NewOutboxPublisher()},
		repository.NewTransactionManager(db), nil, publisher.NewOutboxPublisher())
	require.Error(t, svc.RateOrder(context.Background(), orderEvent()))
	assert.Zero(t, count(t, db, &repository.ChargeModel{}))
	assert.Zero(t, count(t, db, &repository.OutboxEventModel{}))
}

type pricer struct{ net, tax json.Number }

func (p pricer) PriceUsage(context.Context, domain.UsagePriceQuery) (domain.UsagePriceAnswer, error) {
	rate := json.Number("0.2")
	return domain.UsagePriceAnswer{Currency: "EUR", NetAmount: &p.net, TaxAmount: &p.tax, TaxRate: &rate}, nil
}

func TestRateUsage_AnnouncesTheChargeOnceAndFreeUsageNever(t *testing.T) {
	db := newDB(t)
	u := domain.UsageRecord{ID: uuid.NewString(), CustomerID: "cust-1", OfferingID: "off-1", Type: "data", Quantity: 5,
		Date: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	svc := newService(db, publisher.NewOutboxPublisher(), pricer{net: "10", tax: "2"})
	res, err := svc.RateUsage(context.Background(), u)
	require.NoError(t, err)
	_, err = svc.RateUsage(context.Background(), u)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{res.Charge.ID: true}, eventChargeIDs(t, db), "one event, none for the redelivery")

	free := newService(db, publisher.NewOutboxPublisher(), pricer{net: "0", tax: "0"})
	u.ID = uuid.NewString()
	res, err = free.RateUsage(context.Background(), u)
	require.NoError(t, err)
	assert.True(t, res.Free)
	assert.EqualValues(t, 1, count(t, db, &repository.OutboxEventModel{}), "free usage is not announced")
	assert.EqualValues(t, 2, count(t, db, &repository.ChargeModel{}), "but it is stored")
}

// The payload is what docs/interfaces/billing.json documents: the same field paths, for both kinds of
// charge (an order field or a usage field is only present for its kind), and the document names
// the publisher and the exchange.
func TestChargeCreatedPayloadMatchesTheInterfaceDocument(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "billing.json"))
	require.NoError(t, err)
	var iface map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &iface))
	entry, ok := iface[publisher.RoutingKeyChargeCreated]
	require.True(t, ok)
	var doc struct {
		Description string         `json:"description"`
		Payload     map[string]any `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(entry, &doc))
	assert.Contains(t, doc.Description, "services/rating")
	assert.Contains(t, doc.Description, publisher.ExchangeBilling)

	db := newDB(t)
	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		for _, c := range []domain.Charge{orderCharge(), usageCharge()} {
			if err := publisher.NewOutboxPublisher().PublishChargeCreated(ctx, c); err != nil {
				return err
			}
		}
		return nil
	}))
	var rows []repository.OutboxEventModel
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 2)
	published := map[string]bool{}
	for _, r := range rows {
		var fields any
		require.NoError(t, json.Unmarshal(r.Payload, &fields))
		flatten("", fields, published)
	}
	documented := map[string]bool{}
	flatten("", any(doc.Payload), documented)
	assert.Equal(t, documented, published)
}

// flatten collects the path of every field: objects join their keys with ".", an array's
// elements (any of them) are named "[]". An optional key of the document ends in "?".
func flatten(prefix string, v any, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			flatten(prefix+"."+strings.TrimSuffix(k, "?"), child, out)
		}
	case []any:
		for _, child := range x {
			flatten(prefix+"[]", child, out)
		}
	default:
		out[prefix] = true
	}
}
