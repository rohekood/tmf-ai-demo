package domain_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/core/domain"
)

func TestNewMessage_BuildsTheNotificationOfEachType(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.FixedZone("x", 3600))
	orderID := uuid.NewString()

	created := domain.NewMessage(domain.TypeOrderCreated, "cust-1", orderID, now)
	completed := domain.NewMessage(domain.TypeOrderCompleted, "cust-1", orderID, now)

	assert.NotEqual(t, created.ID, completed.ID)
	_, err := uuid.Parse(created.ID)
	require.NoError(t, err)
	assert.Equal(t, "Order received", created.Subject)
	assert.Contains(t, created.Content, orderID)
	assert.Equal(t, "Order completed", completed.Subject)
	assert.Contains(t, completed.Content, orderID)
	for _, m := range []domain.Message{created, completed} {
		assert.Equal(t, domain.StateInitial, m.State)
		assert.Equal(t, domain.ChannelLog, m.ChannelType)
		assert.Equal(t, "cust-1", m.CustomerID)
		assert.Equal(t, orderID, m.OrderID)
		assert.Equal(t, now.UTC(), m.CreatedAt)
		assert.Nil(t, m.SendTime)
	}
}

func TestNewMessage_HeldCancelledAndRejectedHaveTheirOwnText(t *testing.T) {
	orderID := uuid.NewString()
	want := map[string]string{
		domain.TypeOrderHeld: "Order on hold", domain.TypeOrderCancelled: "Order cancelled", domain.TypeOrderRejected: "Order not approved",
	}
	for typ, subject := range want {
		m := domain.NewMessage(typ, "cust-1", orderID, time.Now())
		assert.Equal(t, subject, m.Subject, typ)
		assert.Equal(t, typ, m.Type)
		assert.Contains(t, m.Content, orderID)
		assert.Equal(t, domain.StateInitial, m.State)
	}
}

func TestOrderEventValidate(t *testing.T) {
	ok := uuid.NewString()
	assert.NoError(t, domain.OrderEvent{OrderID: ok, CustomerID: "c"}.Validate())
	assert.NoError(t, domain.OrderEvent{OrderID: ok}.Validate(), "an empty customerId is the use case's to skip")
	assert.ErrorIs(t, domain.OrderEvent{OrderID: "nope", CustomerID: "c"}.Validate(), domain.ErrInvalidEvent)
	assert.ErrorIs(t, domain.OrderEvent{OrderID: ok, CustomerID: strings.Repeat("x", 129)}.Validate(), domain.ErrInvalidEvent)
	assert.NoError(t, domain.OrderEvent{OrderID: ok, CustomerID: strings.Repeat("x", 128)}.Validate())
}

func TestValidCustomerID(t *testing.T) {
	assert.False(t, domain.ValidCustomerID(""))
	assert.True(t, domain.ValidCustomerID("c"))
	assert.True(t, domain.ValidCustomerID(strings.Repeat("x", 128)))
	assert.False(t, domain.ValidCustomerID(strings.Repeat("x", 129)))
}

func TestPointsRule(t *testing.T) {
	tests := []struct {
		name     string
		items    string
		points   int64
		basis    string
		currency string
	}{
		{"no items at all", ``, 0, "0.00", ""},
		{"null items", `null`, 0, "0.00", ""},
		{"an empty list", `[]`, 0, "0.00", ""},
		{"one item, quantity one", `[{"unitAmount": 49.99, "currency": "EUR", "quantity": 1}]`, 49, "49.99", "EUR"},
		{"a missing quantity counts once", `[{"unitAmount": 10, "currency": "EUR"}]`, 10, "10.00", "EUR"},
		{"quantity multiplies", `[{"unitAmount": 19.99, "quantity": 3, "currency": "EUR"}]`, 59, "59.97", "EUR"},
		{"items add up before rounding down", `[{"unitAmount": 0.6, "quantity": 1},{"unitAmount": 0.6, "currency": "SEK"}]`, 1, "1.20", "SEK"},
		{"a quantity of zero adds nothing", `[{"unitAmount": 10, "quantity": 0}]`, 0, "0.00", ""},
		{"below one currency unit earns nothing", `[{"unitAmount": 0.99, "currency": "EUR"}]`, 0, "0.99", "EUR"},
		{"the recurring itemPrice wins over unitAmount", `[{"unitAmount": 1, "currency": "EUR", "quantity": 2, "itemPrice": [{"priceType": "recurring", "unitPrice": 30}]}]`, 60, "60.00", "EUR"},
		{"a one-time fee earns nothing", `[{"unitAmount": 20, "currency": "EUR", "itemPrice": [{"priceType": "oneTime", "unitPrice": 99}, {"priceType": "recurring", "unitPrice": 20}]}]`, 20, "20.00", "EUR"},
		{"an item priced by a one-time fee only falls back to unitAmount", `[{"unitAmount": 5, "itemPrice": [{"priceType": "oneTime", "unitPrice": 99}]}]`, 5, "5.00", ""},
		{"a recurring entry without a price falls back to unitAmount", `[{"unitAmount": 7, "itemPrice": [{"priceType": "recurring"}]}]`, 7, "7.00", ""},
		{"an item with no price adds nothing", `[{"quantity": 4, "currency": "EUR"},{"unitAmount": 3}]`, 3, "3.00", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			points, basis, currency, err := domain.PointsRule(json.RawMessage(tt.items), false)
			require.NoError(t, err)
			assert.Equal(t, tt.points, points)
			assert.Equal(t, tt.basis, basis)
			assert.Equal(t, tt.currency, currency)
		})
	}
}

func TestPointsRule_RefusesWhatCanNeverBeProcessed(t *testing.T) {
	for name, items := range map[string]string{
		"not a list":        `{"unitAmount": 1}`,
		"not JSON":          `[`,
		"negative price":    `[{"unitAmount": -1}]`,
		"negative quantity": `[{"unitAmount": 1, "quantity": -1}]`,
		"quantity text":     `[{"unitAmount": 1, "quantity": "many"}]`,
		"price text":        `[{"unitAmount": "cheap"}]`,
		"out of range":      `[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1e30, "taxRate": 0}]}]`,
		"over the cap":      `[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1000000000001, "taxRate": 0}]}]`,
		"tax rate text":     `[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": "x"}]}]`,
		"negative tax rate": `[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": -0.1}]}]`,
		"tax rate above 1":  `[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": 1.1}]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := domain.PointsRule(json.RawMessage(items), true)
			assert.ErrorIs(t, err, domain.ErrInvalidEvent)
		})
	}
}

func TestPointsRule_GrossAddsTheItemsTaxRate(t *testing.T) {
	const items = `[{"quantity": 2, "currency": "EUR", "itemPrice": [{"priceType": "recurring", "unitPrice": 49.99, "taxRate": 0.2}]},
		{"unitAmount": 10, "currency": "EUR", "itemPrice": [{"priceType": "recurring", "unitPrice": 10, "taxRate": 0}]},
		{"itemPrice": [{"priceType": "recurring", "unitPrice": 5, "taxRate": 0}]}]`
	points, basis, _, err := domain.PointsRule(json.RawMessage(items), true)
	require.NoError(t, err)
	assert.Equal(t, int64(134), points, "2 x 49.99 x 1.2 = 119.976, plus the 10 and 5 at an explicit 0%")
	assert.Equal(t, "134.98", basis)

	points, basis, _, err = domain.PointsRule(json.RawMessage(items), false)
	require.NoError(t, err)
	assert.Equal(t, int64(114), points, "net ignores the tax rate")
	assert.Equal(t, "114.98", basis)

	_, _, _, err = domain.PointsRule(json.RawMessage(`[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": 7}]}]`), false)
	assert.NoError(t, err, "net never reads the tax rate")
}

func TestRules_ExpiresAt(t *testing.T) {
	at := time.Date(2026, 1, 31, 10, 0, 0, 0, time.FixedZone("x", 3600))
	assert.Nil(t, domain.Rules{}.ExpiresAt(at), "the default: points never expire")
	assert.Nil(t, domain.Rules{ExpiryDays: -1}.ExpiresAt(at))
	got := domain.Rules{ExpiryDays: 365}.ExpiresAt(at)
	require.NotNil(t, got)
	assert.Equal(t, time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC), *got)
}

func TestCustomerType(t *testing.T) {
	for in, want := range map[string]string{
		"Individual": domain.CustomerB2C, "individual": domain.CustomerB2C, " Individual\n": domain.CustomerB2C,
		"Organization": domain.CustomerB2B, "ORGANIZATION": domain.CustomerB2B,
	} {
		got, err := domain.CustomerType(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", " ", "Robot", "B2B", "Organisation"} {
		_, err := domain.CustomerType(in)
		assert.ErrorIs(t, err, domain.ErrUnclassifiedCustomer, "%q is not guessed at", in)
	}
}

func TestRules_Defaults(t *testing.T) {
	assert.EqualValues(t, 10_000, domain.Rules{}.PointValue(), "1 point = 0.01")
	assert.EqualValues(t, 5_000, domain.Rules{}.MaxShare(), "at most 50%")
	assert.EqualValues(t, 10_000, domain.Rules{PointValueMicro: -1}.PointValue())
	assert.EqualValues(t, 5_000, domain.Rules{MaxShareBP: -1}.MaxShare())
	assert.EqualValues(t, 250_000, domain.Rules{PointValueMicro: 250_000}.PointValue())
	assert.EqualValues(t, 10_000, domain.Rules{MaxShareBP: 10_000}.MaxShare())
}

func TestRules_Limit(t *testing.T) {
	for name, tc := range map[string]struct {
		rules  domain.Rules
		amount string
		points int64
		money  string
	}{
		"defaults":          {domain.Rules{}, "100.00", 5000, "50.00"},
		"rounds down":       {domain.Rules{}, "0.03", 1, "0.01"},
		"too small for one": {domain.Rules{}, "0.01", 0, "0.00"},
		"whole units":       {domain.Rules{}, "20", 1000, "10.00"},
		"point worth 0.05":  {domain.Rules{PointValueMicro: 50_000, MaxShareBP: 2_500}, "100", 500, "25.00"},
		"the whole order":   {domain.Rules{MaxShareBP: 10_000}, "12.34", 1234, "12.34"},
		"sub-cent value":    {domain.Rules{PointValueMicro: 1_234, MaxShareBP: 10_000}, "1", 810, "0.99"},
	} {
		got, err := tc.rules.Limit(tc.amount, "EUR")
		require.NoError(t, err, name)
		assert.Equal(t, domain.RedemptionLimit{MaxPoints: tc.points, MaxDiscount: tc.money}, got, name)
	}
	for _, bad := range []string{"", "0", "-1", "abc", "1e3", "1.1234567", "1.", ".5", "1,5", "9999999999999"} {
		_, err := domain.Rules{}.Limit(bad, "EUR")
		assert.ErrorIs(t, err, domain.ErrInvalidRequest, "%q", bad)
	}
	for _, bad := range []string{"", "eur", "EU", "EURO", "E1R", " EUR"} {
		_, err := domain.Rules{}.Limit("10", bad)
		assert.ErrorIs(t, err, domain.ErrInvalidRequest, "currency %q", bad)
	}
	_, err := domain.Rules{PointValueMicro: 1, MaxShareBP: 10_000}.Limit("999999999999", "EUR")
	assert.NoError(t, err, "the largest amount still fits")
}

func TestParseMicro(t *testing.T) {
	for in, want := range map[string]int64{"0": 0, "12": 12_000_000, "12.5": 12_500_000, "0.000001": 1, "007.10": 7_100_000} {
		got, err := domain.ParseMicro(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
}

func TestMinorUnits(t *testing.T) {
	// Every currency the function knows (ISO 4217 minor units), plus a few two-decimal ones and a
	// code it does not list.
	want := map[string]int{"EUR": 2, "USD": 2, "GBP": 2, "XYZ": 2}
	for _, c := range []string{"BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "UYI",
		"VND", "VUV", "XAF", "XOF", "XPF"} {
		want[c] = 0
	}
	for _, c := range []string{"BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND"} {
		want[c] = 3
	}
	for _, c := range []string{"CLF", "UYW"} {
		want[c] = 4
	}
	for cur, exp := range want {
		got, err := domain.MinorUnits(cur)
		require.NoError(t, err, cur)
		assert.Equal(t, exp, got, cur)
	}
	for _, bad := range []string{"", "eur", "EU", "EURO", "E1R"} {
		_, err := domain.MinorUnits(bad)
		assert.ErrorIs(t, err, domain.ErrInvalidRequest, bad)
	}
}

func TestRules_DiscountIsRoundedDownToTheCurrencyMinorUnit(t *testing.T) {
	r := domain.Rules{PointValueMicro: 1_234, MaxShareBP: 10_000} // 1 point = 0.001234
	for name, tc := range map[string]struct {
		points int64
		cur    string
		want   string
	}{
		"euro cents, down":   {810, "EUR", "0.99"},
		"yen, whole units":   {810_000, "JPY", "999"},
		"yen, down not up":   {1_000, "JPY", "1"},
		"dinar, three":       {810, "KWD", "0.999"},
		"dinar, down":        {999, "KWD", "1.232"},
		"zero":               {0, "EUR", "0.00"},
		"zero yen":           {0, "JPY", "0"},
		"below one yen":      {100, "JPY", "0"},
		"default value, EUR": {40, "EUR", "0.04"},
	} {
		assert.Equal(t, tc.want, r.Discount(tc.points, tc.cur), name)
	}
	assert.Equal(t, "0.40", domain.Rules{}.Discount(40, "EUR"))
	assert.Equal(t, "0", domain.Rules{}.Discount(40, "JPY"), "0.40 yen is not a payable amount")
	assert.Equal(t, "0.400", domain.Rules{}.Discount(40, "KWD"))
	assert.Equal(t, "0.40", domain.Rules{}.Discount(40, "not a code"), "Limit and Redeem refuse it first; two decimals as the fallback")
}

func TestPointsRule_GrossRefusesAPricedItemOfUnknownVAT(t *testing.T) {
	for name, items := range map[string]string{
		"no taxRate":        `[{"id": "i1", "offeringId": "o1", "itemPrice": [{"priceType": "recurring", "unitPrice": 10}]}]`,
		"null taxRate":      `[{"id": "i1", "itemPrice": [{"priceType": "recurring", "unitPrice": 10, "taxRate": null}]}]`,
		"unitAmount only":   `[{"id": "i1", "unitAmount": 10}]`,
		"after a taxed one": `[{"unitAmount": 1, "itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": 0.2}]}, {"id": "i1", "unitAmount": 10}]`,
		"only a one-time":   `[{"id": "i1", "unitAmount": 10, "itemPrice": [{"priceType": "oneTime", "unitPrice": 5, "taxRate": 0.2}]}]`,
	} {
		_, _, _, err := domain.PointsRule(json.RawMessage(items), true)
		require.ErrorIs(t, err, domain.ErrInvalidEvent, name)
		assert.Contains(t, err.Error(), "item i1", name)
		assert.Contains(t, err.Error(), "no taxRate", name)
	}
	_, _, _, err := domain.PointsRule(json.RawMessage(`[{"id": "i1", "offeringId": "o1", "unitAmount": 10}]`), true)
	assert.ErrorContains(t, err, "offering o1")

	// Not a priced item: nothing to add VAT to. An explicit 0 is a known rate. Net never reads it.
	for name, tc := range map[string]struct {
		items string
		gross bool
		want  int64
	}{
		"free item":      {`[{"unitAmount": 0}, {"itemPrice": [{"priceType": "recurring", "unitPrice": 0}]}]`, true, 0},
		"no price":       {`[{"id": "i1"}]`, true, 0},
		"explicit zero":  {`[{"unitAmount": 10, "itemPrice": [{"priceType": "recurring", "unitPrice": 10, "taxRate": 0}]}]`, true, 10},
		"net unitAmount": {`[{"unitAmount": 10}]`, false, 10},
		"net no rate":    {`[{"itemPrice": [{"priceType": "recurring", "unitPrice": 10}]}]`, false, 10},
	} {
		points, _, _, err := domain.PointsRule(json.RawMessage(tc.items), tc.gross)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, points, name)
	}
}

func validBill() domain.BillEvent {
	return domain.BillEvent{
		BillID: uuid.NewString(), CustomerID: "cust-1", Period: "2026-12", Currency: "EUR",
		Gross: "349.78", AmountDue: "0.00", BillDate: "2026-12-25T10:00:00Z",
	}
}

func TestBillEvent_ValidateRefusesWhatTheNoticeCannotBeBuiltFrom(t *testing.T) {
	require.NoError(t, validBill().Validate())

	for name, mutate := range map[string]func(*domain.BillEvent){
		"bill id not a uuid":   func(e *domain.BillEvent) { e.BillID = "b1" },
		"no customer":          func(e *domain.BillEvent) { e.CustomerID = "" },
		"customer too long":    func(e *domain.BillEvent) { e.CustomerID = strings.Repeat("c", 129) },
		"period not a month":   func(e *domain.BillEvent) { e.Period = "december" },
		"currency lower case":  func(e *domain.BillEvent) { e.Currency = "eur" },
		"currency not a code":  func(e *domain.BillEvent) { e.Currency = "EURO" },
		"gross not a decimal":  func(e *domain.BillEvent) { e.Gross = "12,5" },
		"due negative":         func(e *domain.BillEvent) { e.AmountDue = "-1.00" },
		"due carries markup":   func(e *domain.BillEvent) { e.AmountDue = "1.00<script>" },
		"bill date not a time": func(e *domain.BillEvent) { e.BillDate = "yesterday" },
	} {
		e := validBill()
		mutate(&e)
		assert.ErrorIs(t, e.Validate(), domain.ErrInvalidEvent, name)
	}
}

func TestNewBillMessage_CarriesTheBillAndNothingPersonal(t *testing.T) {
	e := validBill()
	e.AmountDue = "12.00"

	m := domain.NewBillMessage(e, time.Date(2026, 12, 25, 12, 0, 0, 0, time.FixedZone("x", 3600)))

	assert.Equal(t, domain.TypeBillIssued, m.Type)
	assert.Equal(t, domain.StateInitial, m.State)
	assert.Equal(t, domain.ChannelLog, m.ChannelType)
	assert.Equal(t, e.BillID, m.BillID)
	assert.Empty(t, m.OrderID)
	assert.Equal(t, "cust-1", m.CustomerID)
	assert.Equal(t, "New bill", m.Subject)
	assert.Equal(t, "Your bill "+e.BillID+" for 2026-12 is ready. Total 349.78 EUR, amount due 12.00 EUR. Bill date 2026-12-25T10:00:00Z.", m.Content)
	assert.Equal(t, time.UTC, m.CreatedAt.Location())
	_, err := uuid.Parse(m.ID)
	assert.NoError(t, err)
}

func TestMessageRef_NamesTheBillOrTheOrder(t *testing.T) {
	key, id := domain.Message{OrderID: "o1"}.Ref()
	assert.Equal(t, [2]string{"orderId", "o1"}, [2]string{key, id})
	key, id = domain.Message{BillID: "b1"}.Ref()
	assert.Equal(t, [2]string{"billId", "b1"}, [2]string{key, id})
	key, id = domain.Message{AppointmentID: "a1"}.Ref()
	assert.Equal(t, [2]string{"appointmentId", "a1"}, [2]string{key, id})
}

func TestAppointmentEvent_ValidateRefusesWhatTheNoticeCannotBeBuiltFrom(t *testing.T) {
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	ok := domain.AppointmentEvent{AppointmentID: uuid.NewString(), CustomerID: "c1", Start: start, End: start.Add(time.Hour)}
	assert.NoError(t, ok.Validate(true))

	for name, mutate := range map[string]func(*domain.AppointmentEvent){
		"appointment id not a UUID":  func(e *domain.AppointmentEvent) { e.AppointmentID = "nope" },
		"customer id too long":       func(e *domain.AppointmentEvent) { e.CustomerID = strings.Repeat("x", 129) },
		"slot ends before it starts": func(e *domain.AppointmentEvent) { e.End = e.Start.Add(-time.Hour) },
		"empty slot":                 func(e *domain.AppointmentEvent) { e.End = e.Start },
		"no slot":                    func(e *domain.AppointmentEvent) { e.Start, e.End = time.Time{}, time.Time{} },
	} {
		e := ok
		mutate(&e)
		assert.ErrorIs(t, e.Validate(true), domain.ErrInvalidEvent, name)
	}
	noSlot := ok
	noSlot.Start, noSlot.End = time.Time{}, time.Time{}
	assert.NoError(t, noSlot.Validate(false), "a completion needs no slot")
	bad := ok
	bad.AppointmentID = "nope"
	assert.ErrorIs(t, bad.Validate(false), domain.ErrInvalidEvent)
}

func TestAppointmentEvent_ValidOrderRefIsAUUID(t *testing.T) {
	assert.True(t, domain.AppointmentEvent{OrderID: uuid.NewString()}.ValidOrderRef())
	assert.False(t, domain.AppointmentEvent{OrderID: "WO-by-hand"}.ValidOrderRef())
	assert.False(t, domain.AppointmentEvent{}.ValidOrderRef())
}

func TestNewAppointmentMessage_BuildsTheBookedAndCompletedTexts(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.FixedZone("x", 3600))
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	e := domain.AppointmentEvent{AppointmentID: uuid.NewString(), Start: start, End: start.Add(2 * time.Hour)}

	booked := domain.NewAppointmentMessage(domain.TypeAppointmentBooked, "c1", e, now)
	assert.Equal(t, "Appointment booked", booked.Subject)
	assert.Equal(t, "Your installation appointment "+e.AppointmentID+" is booked for 2027-01-05T09:00:00Z to 2027-01-05T11:00:00Z.", booked.Content)
	done := domain.NewAppointmentMessage(domain.TypeAppointmentCompleted, "c1", e, now)
	assert.Equal(t, "Appointment completed", done.Subject)
	assert.Equal(t, "Your installation appointment "+e.AppointmentID+" is completed.", done.Content)
	for _, m := range []domain.Message{booked, done} {
		assert.Equal(t, e.AppointmentID, m.AppointmentID)
		assert.Empty(t, m.OrderID)
		assert.Empty(t, m.BillID)
		assert.Equal(t, "c1", m.CustomerID)
		assert.Equal(t, domain.StateInitial, m.State)
		assert.Equal(t, domain.ChannelLog, m.ChannelType)
		assert.Equal(t, time.UTC, m.CreatedAt.Location())
		assert.NotEmpty(t, m.ID)
	}
	assert.Equal(t, domain.TypeAppointmentCompleted, done.Type)
}

func TestReasonOf_NamesWhyAnErrorDeadLettered(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"unclassified customer", domain.ErrUnclassifiedCustomer, domain.ReasonUnclassifiedCustomer},
		{"wrapped unclassified customer", fmt.Errorf("order o1: %w", domain.ErrUnclassifiedCustomer), domain.ReasonUnclassifiedCustomer},
		{"unknown VAT wins over the invalid event it comes with", errors.Join(domain.ErrInvalidEvent, domain.ErrUnknownVAT), domain.ReasonUnknownVAT},
		{"customer lookup", domain.ErrCustomerLookup, domain.ReasonCustomerLookupFailed},
		{"invalid event", domain.ErrInvalidEvent, domain.ReasonInvalidEvent},
		{"anything else", errors.New("database down"), domain.ReasonOther},
		{"nil", nil, domain.ReasonOther},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.ReasonOf(tc.err)
			assert.Equal(t, tc.want, got)
			assert.True(t, domain.ValidReason(got))
		})
	}
}

func TestValidReason(t *testing.T) {
	for _, r := range []string{
		domain.ReasonUnclassifiedCustomer, domain.ReasonUnknownVAT, domain.ReasonCustomerLookupFailed,
		domain.ReasonInvalidEvent, domain.ReasonOther,
	} {
		assert.True(t, domain.ValidReason(r), r)
	}
	for _, r := range []string{"", "Other", "unknown", "dead_lettered"} {
		assert.False(t, domain.ValidReason(r), r)
	}
}

func TestDeadLetter_EventKeepsWhatTheAccrualNeeds(t *testing.T) {
	items := json.RawMessage(`[{"id":"i1"}]`)
	d := domain.DeadLetter{OrderID: "o1", CustomerID: "c1", Items: items, Reason: domain.ReasonOther, Detail: "x"}

	assert.Equal(t, domain.OrderEvent{OrderID: "o1", CustomerID: "c1", Items: items}, d.Event())
}

func TestReplayRefused_ReportsReasonAndUnwrapsCause(t *testing.T) {
	var err error = &domain.ReplayRefused{Reason: domain.ReasonUnclassifiedCustomer, Err: domain.ErrUnclassifiedCustomer}

	assert.Equal(t, "replay refused (unclassified_customer): "+domain.ErrUnclassifiedCustomer.Error(), err.Error())
	assert.ErrorIs(t, err, domain.ErrUnclassifiedCustomer)
	assert.NotErrorIs(t, err, domain.ErrCustomerLookup)
	var refused *domain.ReplayRefused
	require.ErrorAs(t, fmt.Errorf("wrapped: %w", err), &refused)
	assert.Equal(t, domain.ReasonUnclassifiedCustomer, refused.Reason)
}

func TestRules_DiscountInFourDecimalCurrenciesIsExactAndRoundedDown(t *testing.T) {
	r := domain.Rules{PointValueMicro: 1_234, MaxShareBP: 10_000} // 1 point = 0.001234
	for _, cur := range []string{"CLF", "UYW"} {
		assert.Equal(t, "0.0012", r.Discount(1, cur), cur+": 0.001234 rounded down, not 0.00")
		assert.Equal(t, "1.2340", r.Discount(1000, cur), cur+": exact, four decimals")
		assert.Equal(t, "0.0000", r.Discount(0, cur), cur)
	}
	limit, err := r.Limit("1.00", "CLF")
	require.NoError(t, err)
	assert.Equal(t, int64(810), limit.MaxPoints) // floor(1 / 0.001234)
	assert.Equal(t, "0.9995", limit.MaxDiscount, "810 x 0.001234 = 0.99954, never rounded up")
}

func TestCanonicalCustomerID(t *testing.T) {
	const lower = "0a1b2c3d-0000-4000-8000-abcdef012345"
	for _, in := range []string{lower, "0A1B2C3D-0000-4000-8000-ABCDEF012345", "{" + lower + "}", "urn:uuid:" + lower, "0a1b2c3d00004000" + "8000abcdef012345", "  " + lower + "\n"} {
		assert.Equal(t, lower, domain.CanonicalCustomerID(in), in)
	}
	for in, want := range map[string]string{"": "", "  ": "", " Cust-1 ": "Cust-1", "x" + lower + "y": "x" + lower + "y"} {
		assert.Equal(t, want, domain.CanonicalCustomerID(in), in)
	}
}
