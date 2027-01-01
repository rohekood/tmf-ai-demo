package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var now = time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.UTC)

func TestNewAccount(t *testing.T) {
	a, err := NewAccount("  cust-1 ", "", "", now)
	require.NoError(t, err)
	assert.Equal(t, "cust-1", a.CustomerID)
	assert.Equal(t, "Billing account of customer cust-1", a.Name, "the name defaults to one naming the customer")
	assert.Equal(t, AccountActive, a.State)
	assert.NotEmpty(t, a.ID)
	assert.Equal(t, now.Truncate(time.Microsecond), a.CreatedAt, "timestamps are kept at the database's microsecond precision")
	assert.Equal(t, a.CreatedAt, a.UpdatedAt)
	assert.True(t, a.NameDerived, "a defaulted name is derived")

	named, err := NewAccount("cust-1", "Main", "the one", now)
	require.NoError(t, err)
	assert.Equal(t, "Main", named.Name)
	assert.Equal(t, "the one", named.Description)
	assert.False(t, named.NameDerived, "a name a client chose is not derived")
}

func TestAccountStateFor(t *testing.T) {
	for in, want := range map[string]string{
		"Active": AccountActive, "active": AccountActive, " ACTIVE ": AccountActive,
		"Suspended": AccountInactive, "Closed": AccountClosed,
	} {
		got, err := AccountStateFor(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "Pending", "deleted"} {
		_, err := AccountStateFor(in)
		require.Error(t, err, in)
		assert.True(t, errors.Is(err, ErrInvalid), in)
	}
}

func TestNewAccountRejects(t *testing.T) {
	for name, tc := range map[string]struct{ customer, accountName, description string }{
		"blank customer":   {"   ", "", ""},
		"long customer":    {strings.Repeat("c", 256), "", ""},
		"long name":        {"c", strings.Repeat("n", 256), ""},
		"long description": {"c", "", strings.Repeat("d", 1001)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewAccount(tc.customer, tc.accountName, tc.description, now)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrInvalid))
		})
	}
}

func TestParseAmount(t *testing.T) {
	for in, want := range map[string]int64{
		"1": 100, "0.01": 1, "12.5": 1250, "12.50": 1250, "999.99": 99999, "1000": 100000, "999999999.99": MaxAmountMinor,
	} {
		got, err := ParseAmount(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "0", "0.00", "-1", "1.234", "1e2", "1.", ".5", "abc", "1000000000", "1/2", " 1"} {
		_, err := ParseAmount(in)
		require.Error(t, err, in)
		assert.True(t, errors.Is(err, ErrInvalid), in)
	}
}

func validRequest() CaptureRequest {
	return CaptureRequest{
		AccountID: "a1", IdempotencyKey: "key-1", Name: "n", Description: "d",
		PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 1250,
	}
}

func TestCaptureRequestValidate(t *testing.T) {
	require.NoError(t, validRequest().Validate())
	forBill := validRequest()
	forBill.BillID = "6f1c1d1e-0000-4000-8000-000000000001"
	require.NoError(t, forBill.Validate(), "a payment may name the customer bill it pays")
	for name, mut := range map[string]func(*CaptureRequest){
		"blank key":            func(r *CaptureRequest) { r.IdempotencyKey = " " },
		"long key":             func(r *CaptureRequest) { r.IdempotencyKey = strings.Repeat("k", 256) },
		"blank method":         func(r *CaptureRequest) { r.PaymentMethodID = "" },
		"long method":          func(r *CaptureRequest) { r.PaymentMethodID = strings.Repeat("m", 101) },
		"lower-case unit":      func(r *CaptureRequest) { r.Currency = "eur" },
		"short unit":           func(r *CaptureRequest) { r.Currency = "EU" },
		"zero amount":          func(r *CaptureRequest) { r.AmountMinor = 0 },
		"amount over limit":    func(r *CaptureRequest) { r.AmountMinor = MaxAmountMinor + 1 },
		"long name":            func(r *CaptureRequest) { r.Name = strings.Repeat("n", 256) },
		"long description":     func(r *CaptureRequest) { r.Description = strings.Repeat("d", 1001) },
		"negative amount":      func(r *CaptureRequest) { r.AmountMinor = -5 },
		"unprintable key":      func(r *CaptureRequest) { r.IdempotencyKey = "a\nb" },
		"non-ascii unit":       func(r *CaptureRequest) { r.Currency = "EU\u00c9" },
		"digit-only unit":      func(r *CaptureRequest) { r.Currency = "123" },
		"punctuated unit":      func(r *CaptureRequest) { r.Currency = "E-R" },
		"whitespace unit":      func(r *CaptureRequest) { r.Currency = "E R" },
		"lowercase in unit":    func(r *CaptureRequest) { r.Currency = "EuR" },
		"unprintable method":   func(r *CaptureRequest) { r.PaymentMethodID = "pm\t1" },
		"card number":          func(r *CaptureRequest) { r.PaymentMethodID = "4111111111111111" },
		"grouped card number":  func(r *CaptureRequest) { r.PaymentMethodID = "4111-1111-1111-1111" },
		"bill that is no uuid": func(r *CaptureRequest) { r.BillID = "bill-1" },
	} {
		t.Run(name, func(t *testing.T) {
			r := validRequest()
			mut(&r)
			err := r.Validate()
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrInvalid))
		})
	}
}

func TestHashTellsRequestsApart(t *testing.T) {
	base := validRequest()
	assert.Equal(t, base.Hash(), validRequest().Hash(), "the same request hashes the same")
	assert.Len(t, base.Hash(), 64)

	other := validRequest()
	other.IdempotencyKey = "key-2"
	assert.Equal(t, base.Hash(), other.Hash(), "the key is the lookup, not part of the fingerprint")

	for name, mut := range map[string]func(*CaptureRequest){
		"account":     func(r *CaptureRequest) { r.AccountID = "a2" },
		"name":        func(r *CaptureRequest) { r.Name = "other" },
		"description": func(r *CaptureRequest) { r.Description = "other" },
		"method":      func(r *CaptureRequest) { r.PaymentMethodID = "pm-2" },
		"currency":    func(r *CaptureRequest) { r.Currency = "USD" },
		"amount":      func(r *CaptureRequest) { r.AmountMinor = 1251 },
		"bill":        func(r *CaptureRequest) { r.BillID = "6f1c1d1e-0000-4000-8000-000000000001" },
		"off session": func(r *CaptureRequest) { r.OffSession = true },
	} {
		r := validRequest()
		mut(&r)
		assert.NotEqual(t, base.Hash(), r.Hash(), name)
	}
	// Fields never run into each other: moving a character from one field to the next changes the hash.
	a, b := validRequest(), validRequest()
	a.Name, a.Description = "ab", "c"
	b.Name, b.Description = "a", "bc"
	assert.NotEqual(t, a.Hash(), b.Hash())
}

// A payment stored before the bill reference existed has a fingerprint of the six original fields:
// leaving the bill out of the print when there is none keeps its retries a replay, not a 422.
func TestHashOfARequestWithoutABillIsTheOriginalFingerprint(t *testing.T) {
	sum := sha256.Sum256([]byte(`["a1","n","d","pm-1","EUR",1250]`))
	assert.Equal(t, hex.EncodeToString(sum[:]), validRequest().Hash())
}

func TestNewPayment(t *testing.T) {
	r := validRequest()
	r.BillID = "6f1c1d1e-0000-4000-8000-000000000001"
	assert.Equal(t, r.BillID, NewPayment(r, GatewayResult{Approved: true}, now).BillID)
	r = validRequest()
	p := NewPayment(r, GatewayResult{Approved: true, Reference: "ref-1"}, now)
	assert.NotEmpty(t, p.ID)
	assert.Equal(t, PaymentDone, p.Status)
	assert.Equal(t, "ref-1", p.GatewayReference)
	assert.Empty(t, p.DeclineReason)
	assert.Equal(t, r.Hash(), p.RequestHash)
	assert.Equal(t, r.AccountID, p.AccountID)
	assert.Equal(t, r.IdempotencyKey, p.IdempotencyKey)
	assert.Equal(t, int64(1250), p.AmountMinor)
	assert.Equal(t, "EUR", p.Currency)
	assert.Equal(t, now.Truncate(time.Microsecond), p.PaymentDate)

	declined := NewPayment(r, GatewayResult{Reference: "ref-2", DeclineReason: "over limit"}, now)
	assert.Equal(t, PaymentDeclined, declined.Status)
	assert.Equal(t, "over limit", declined.DeclineReason)
}

func TestValidationErrorIsInvalidAndReadable(t *testing.T) {
	err := invalid("the %s is bad", "thing")
	assert.True(t, errors.Is(err, ErrInvalid))
	assert.Equal(t, "the thing is bad", err.Error())
}

func TestBillingAccountNameFor(t *testing.T) {
	assert.Equal(t, "Billing account of Ada Lovelace", BillingAccountNameFor("  Ada Lovelace "))
	assert.Equal(t, "", BillingAccountNameFor(" \t"), "no name: NewAccount names the account after the customer id")

	long := BillingAccountNameFor(strings.Repeat("é", 400))
	assert.LessOrEqual(t, len(long), 255, "never longer than the column")
	assert.True(t, utf8.ValidString(long), "cut on a character boundary")
	assert.True(t, strings.HasPrefix(long, "Billing account of é"))

	_, err := NewAccount("cust-1", long, "", time.Now())
	assert.NoError(t, err, "a customer with any name still gets an account")
}

func TestRefundHelpers(t *testing.T) {
	assert.Equal(t, "refund-p1", RefundKeyFor("p1"))
	assert.Equal(t, "0.00", FormatAmount(0))
	assert.Equal(t, "0.05", FormatAmount(5))
	assert.Equal(t, "36.30", FormatAmount(3630))
	minor, err := ParseAmount(FormatAmount(123456))
	require.NoError(t, err)
	assert.EqualValues(t, 123456, minor, "the inverse of ParseAmount")

	base := RefundRequest{AccountID: "a", IdempotencyKey: "k", PaymentReference: "r", Currency: "EUR", AmountMinor: 100, Reason: "OrderCancelled"}
	assert.Len(t, base.Hash(), 64)
	same := base
	same.IdempotencyKey = "k2"
	assert.Equal(t, base.Hash(), same.Hash(), "the key is the lookup, not part of the fingerprint")
	for name, mut := range map[string]func(*RefundRequest){
		"account":   func(r *RefundRequest) { r.AccountID = "b" },
		"reference": func(r *RefundRequest) { r.PaymentReference = "s" },
		"currency":  func(r *RefundRequest) { r.Currency = "USD" },
		"amount":    func(r *RefundRequest) { r.AmountMinor = 99 },
		"reason":    func(r *RefundRequest) { r.Reason = "Other" },
	} {
		r := base
		mut(&r)
		assert.NotEqual(t, base.Hash(), r.Hash(), name)
	}
}

func TestRefundedEventBody(t *testing.T) {
	p := Payment{ID: "p1", AccountID: "a1", Currency: "EUR", AmountMinor: 1250, RefundReference: "rf-1"}

	assert.Equal(t, map[string]any{
		"paymentId": "p1", "billingAccountId": "a1", "result": "refunded",
		"amount": map[string]string{"value": "12.50", "currency": "EUR"}, "reference": "rf-1",
	}, RefundedEventBody(p, "refunded", ""), "no customer and no bill: both left out")

	p.BillID = "b1"
	body := RefundedEventBody(p, "already_refunded", "c1")
	assert.Equal(t, "c1", body["customerId"])
	assert.Equal(t, "b1", body["billId"])
	assert.Equal(t, "already_refunded", body["result"])
}

func TestCollectRequest(t *testing.T) {
	const bill = "6f1c1d1e-0000-4000-8000-000000000001"
	r := CollectRequest{CustomerID: "cust-1", BillID: bill, Currency: "EUR", AmountMinor: 3630, BillIssuedAt: issued}
	assert.NoError(t, r.Validate())
	assert.Equal(t, "bill-"+bill, BillKeyFor(bill))

	for name, mut := range map[string]func(*CollectRequest){
		"no customer":   func(r *CollectRequest) { r.CustomerID = " " },
		"no bill":       func(r *CollectRequest) { r.BillID = "" },
		"bad bill":      func(r *CollectRequest) { r.BillID = "not-a-uuid" },
		"no issue time": func(r *CollectRequest) { r.BillIssuedAt = time.Time{} },
	} {
		bad := r
		mut(&bad)
		assert.ErrorIs(t, bad.Validate(), ErrInvalid, name)
	}

	c := r.CaptureRequestFor("acc-1", "tok-1")
	assert.NoError(t, c.Validate())
	assert.Equal(t, CaptureRequest{
		AccountID: "acc-1", IdempotencyKey: "bill-" + bill, Name: "Bill", Description: "Customer bill " + bill,
		PaymentMethodID: "tok-1", Currency: "EUR", AmountMinor: 3630, BillID: bill, OffSession: true,
	}, c)
}
