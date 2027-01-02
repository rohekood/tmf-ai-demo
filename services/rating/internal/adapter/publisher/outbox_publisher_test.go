package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/handler"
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

func count(t *testing.T, db *gorm.DB, model any, where ...any) int64 {
	t.Helper()
	var n int64
	q := db.Model(model)
	if len(where) > 0 {
		q = q.Where(where[0], where[1:]...)
	}
	require.NoError(t, q.Count(&n).Error)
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

func (f *failOn) PublishChargeReversed(ctx context.Context, c domain.Charge) error {
	if f.n == 0 {
		return errors.New("outbox down")
	}
	f.n--
	return f.inner.PublishChargeReversed(ctx, c)
}

// reversedEvents returns the charge ids of the evt.billing.charge.reversed rows.
func reversedEvents(t *testing.T, db *gorm.DB) map[string]bool {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, db.Where("routing_key = ?", "evt.billing.charge.reversed").Find(&rows).Error)
	ids := map[string]bool{}
	for _, r := range rows {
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

func cancelOf(orderID string) domain.OrderCancelled {
	return domain.OrderCancelled{OrderID: orderID, Result: domain.CancelResultCancelled}
}

// The whole path with the real repository: a cancel reverses and announces each charge of the order
// once, in one transaction, and a redelivery (either result) announces nothing more.
func TestReverseOrder_AnnouncesEachReversedChargeExactlyOnce(t *testing.T) {
	db := newDB(t)
	svc := newService(db, publisher.NewOutboxPublisher(), nil)
	e := orderEvent()
	require.NoError(t, svc.RateOrder(context.Background(), e))
	var stored []repository.ChargeModel
	require.NoError(t, db.Find(&stored).Error)
	require.Len(t, stored, 2)

	require.NoError(t, svc.ReverseOrder(context.Background(), cancelOf(e.OrderID)))
	want := map[string]bool{stored[0].ID: true, stored[1].ID: true}
	assert.Equal(t, want, reversedEvents(t, db))

	require.NoError(t, svc.ReverseOrder(context.Background(), cancelOf(e.OrderID)))
	require.NoError(t, svc.ReverseOrder(context.Background(), domain.OrderCancelled{OrderID: e.OrderID, Result: domain.CancelResultAlreadyCancelled}))
	assert.Equal(t, want, reversedEvents(t, db))
	assert.EqualValues(t, 2, count(t, db, &repository.OutboxEventModel{}, "routing_key = ?", "evt.billing.charge.reversed"), "one row per charge")
	assert.EqualValues(t, 2, count(t, db, &repository.ChargeModel{}), "the charges are kept")

	var row repository.OutboxEventModel
	require.NoError(t, db.Where("routing_key = ?", "evt.billing.charge.reversed").First(&row).Error)
	assert.Contains(t, string(row.Payload), `"name": "reversedAt"`)
}

// The reversals and their outbox rows commit or roll back together: when the second announcement
// fails nothing is reversed or announced, and the retry reverses and announces both.
func TestReverseOrder_ReversalsAndOutboxRowsRollBackTogether(t *testing.T) {
	db := newDB(t)
	e := orderEvent()
	require.NoError(t, newService(db, publisher.NewOutboxPublisher(), nil).RateOrder(context.Background(), e))

	failing := newService(db, &failOn{inner: publisher.NewOutboxPublisher(), n: 1}, nil)
	require.Error(t, failing.ReverseOrder(context.Background(), cancelOf(e.OrderID)))
	assert.Empty(t, reversedEvents(t, db))
	assert.Zero(t, count(t, db, &reversalRow{}), "no reversal without its announcement")

	require.NoError(t, newService(db, publisher.NewOutboxPublisher(), nil).ReverseOrder(context.Background(), cancelOf(e.OrderID)))
	assert.Len(t, reversedEvents(t, db), 2)
	assert.EqualValues(t, 2, count(t, db, &reversalRow{}))
}

type reversalRow struct{}

func (reversalRow) TableName() string { return "charge_reversals" }

// The reversed event is the created event's resource for the same charge plus reversedAt, on its
// own routing key, and the document describes it (same checks as the created event).
func TestChargeReversedPayloadMatchesTheInterfaceDocument(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "billing.json"))
	require.NoError(t, err)
	var iface map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &iface))
	entry, ok := iface[publisher.RoutingKeyChargeReversed]
	require.True(t, ok)
	assert.Equal(t, "evt.billing.charge.reversed", publisher.RoutingKeyChargeReversed)
	var doc struct {
		Description string         `json:"description"`
		Payload     map[string]any `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(entry, &doc))
	assert.Contains(t, doc.Description, "services/rating")
	assert.Contains(t, doc.Description, "credit note")

	db := newDB(t)
	c := orderCharge()
	c.AccountID = uuid.NewString()
	c.ReversedAt = time.Date(2026, 12, 26, 8, 30, 0, 0, time.FixedZone("x", 7200))
	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		return publisher.NewOutboxPublisher().PublishChargeReversed(ctx, c)
	}))
	var row repository.OutboxEventModel
	require.NoError(t, db.First(&row).Error)
	assert.Equal(t, "evt.billing.charge.reversed", row.RoutingKey)

	dec := json.NewDecoder(strings.NewReader(string(row.Payload)))
	dec.UseNumber()
	var body any
	require.NoError(t, dec.Decode(&body))
	checkValues(t, "", any(doc.Payload), body)
	published, documented := map[string]bool{}, map[string]bool{}
	flatten("", body, published)
	flatten("", any(doc.Payload), documented)
	assert.Equal(t, documented, published)
	rate := body.(map[string]any)["appliedCustomerBillingRate"].(map[string]any)
	assert.Contains(t, rate["characteristic"], map[string]any{"name": "reversedAt", "value": "2026-12-26T06:30:00Z"})
	assert.Equal(t, false, rate["isBilled"])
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

// The payload is what docs/interfaces/billing.json documents, for both kinds of charge: the same
// field paths, and every value as the document types it (the constants @type, @referredType and
// isBilled false, the enumerated type, Money values as decimals with two fraction digits, the tax
// rate with four, ids, dates and ISO 4217 units), and the document names the publisher, the exchange
// and the read API's path (so the href cannot drift from handler.ChargePath).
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
	assert.Contains(t, string(entry), handler.ChargePath+"/<id>")

	db := newDB(t)
	withAccount := orderCharge()
	withAccount.AccountID = uuid.NewString()
	charges := []domain.Charge{orderCharge(), usageCharge(), withAccount}
	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		for _, c := range charges {
			if err := publisher.NewOutboxPublisher().PublishChargeCreated(ctx, c); err != nil {
				return err
			}
		}
		return nil
	}))
	var rows []repository.OutboxEventModel
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 3)
	published := map[string]bool{}
	byID := map[string]domain.Charge{}
	for _, c := range charges {
		byID[c.ID] = c
	}
	for _, r := range rows {
		dec := json.NewDecoder(strings.NewReader(string(r.Payload)))
		dec.UseNumber()
		var body any
		require.NoError(t, dec.Decode(&body))
		flatten("", body, published)
		checkValues(t, "", any(doc.Payload), body)
		rate := body.(map[string]any)["appliedCustomerBillingRate"].(map[string]any)
		id, _ := rate["id"].(string)
		require.Contains(t, byID, id)
		assert.Equal(t, handler.ChargePath+"/"+id, rate["href"], "the href is the read API's address of the charge")
		if acc := byID[id].AccountID; acc != "" {
			ref := rate["billingAccount"].(map[string]any)
			assert.Equal(t, acc, ref["id"])
			assert.Equal(t, "/tmf-api/accountManagement/v4/billingAccount/"+acc, ref["href"])
		}
	}
	documented := map[string]bool{}
	flatten("", any(doc.Payload), documented)
	assert.Equal(t, documented, published)
}

var (
	twoFraction  = regexp.MustCompile(`^\d+\.\d{2}$`)
	fourFraction = regexp.MustCompile(`^\d\.\d{4}$`)
	currencyUnit = regexp.MustCompile(`^[A-Z]{3}$`)
)

// checkValues walks the document and a published body together and checks each value against
// what the document's description of it says: "string: a | b" is one of the listed constants,
// "boolean (always false ...)" is false, "decimal number ..." is a JSON number whose literal has
// the documented fraction digits, "uuid" and "date-time" parse, a plain "string" is a string (an
// ISO 4217 unit three capital letters). An array in the document is one template for every element.
func checkValues(t *testing.T, path string, spec, got any) {
	t.Helper()
	switch s := spec.(type) {
	case map[string]any:
		obj, ok := got.(map[string]any)
		require.Truef(t, ok, "%s is an object", path)
		for k, child := range s {
			v, present := obj[strings.TrimSuffix(k, "?")]
			if !present {
				require.Truef(t, strings.HasSuffix(k, "?"), "%s.%s is documented and missing", path, k)
				continue
			}
			checkValues(t, path+"."+strings.TrimSuffix(k, "?"), child, v)
		}
	case []any:
		arr, ok := got.([]any)
		require.Truef(t, ok, "%s is an array", path)
		require.NotEmptyf(t, arr, "%s has elements", path)
		for _, el := range arr {
			checkValues(t, path+"[]", s[0], el)
		}
	case string:
		checkLeaf(t, path, s, got)
	default:
		t.Fatalf("%s: unsupported document node %T", path, spec)
	}
}

func checkLeaf(t *testing.T, path, spec string, got any) {
	t.Helper()
	switch {
	case strings.HasPrefix(spec, "string: "):
		allowed := strings.Split(strings.TrimPrefix(spec, "string: "), " | ")
		assert.Contains(t, allowed, got, "%s is one of the documented constants", path)
	case strings.HasPrefix(spec, "boolean"):
		b, ok := got.(bool)
		require.Truef(t, ok, "%s is a JSON boolean, got %T", path, got)
		if strings.Contains(spec, "always false") {
			assert.Falsef(t, b, "%s is always false", path)
		}
	case strings.HasPrefix(spec, "decimal number"):
		n, ok := got.(json.Number)
		require.Truef(t, ok, "%s is a JSON number, not %T (a Money value or rate is never a string or a float)", path, got)
		switch {
		case strings.Contains(spec, "two fraction digits"):
			assert.Regexpf(t, twoFraction, n.String(), "%s has two fraction digits", path)
		case strings.Contains(spec, "four decimals"):
			assert.Regexpf(t, fourFraction, n.String(), "%s has four fraction digits", path)
		}
	case strings.HasPrefix(spec, "uuid"):
		s, ok := got.(string)
		require.Truef(t, ok, "%s is a string", path)
		_, err := uuid.Parse(s)
		assert.NoErrorf(t, err, "%s is a uuid", path)
	case strings.HasPrefix(spec, "date-time"):
		s, ok := got.(string)
		require.Truef(t, ok, "%s is a string", path)
		ts, err := time.Parse(time.RFC3339, s)
		require.NoErrorf(t, err, "%s is RFC 3339", path)
		assert.Truef(t, strings.HasSuffix(s, "Z") && ts.Location() == time.UTC, "%s is UTC", path)
	case strings.HasPrefix(spec, "string"):
		s, ok := got.(string)
		require.Truef(t, ok, "%s is a string, got %T", path, got)
		if strings.Contains(spec, "ISO 4217") {
			assert.Regexpf(t, currencyUnit, s, "%s is an ISO 4217 code", path)
		}
	default:
		t.Fatalf("%s: the document's description %q is not one checkValues knows", path, spec)
	}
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
