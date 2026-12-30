package paymentclient_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/paymentclient"
	"tmf/services/billing-invoicing/internal/core/domain"
)

const accountID = "11111111-1111-4111-8111-111111111111"

func payment(id, status, correlator, value, bill string) string {
	item := ""
	if bill != "" {
		item = fmt.Sprintf(`,"paymentItem":[{"item":{"id":"%s","@referredType":"CustomerBill"}}]`, bill)
	}
	return fmt.Sprintf(`{"id":"%s","correlatorId":"%s","status":"%s","amount":{"unit":"EUR","value":%s},"totalAmount":{"unit":"EUR","value":%s}%s}`,
		id, correlator, status, value, value, item)
}

// serve answers the account lookup and the payment list of one account.
func serve(t *testing.T, accounts string, payments func(offset string) string) *paymentclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tmf-api/accountManagement/v4/billingAccount":
			assert.Equal(t, "c 1&x", r.URL.Query().Get("relatedParty.id"), "the customer id is escaped")
			_, _ = fmt.Fprint(w, accounts)
		case "/tmf-api/paymentManagement/v4/payment":
			assert.Equal(t, accountID, r.URL.Query().Get("account.id"), "payments are listed by the account's own uuid, not the customer id")
			assert.Equal(t, "500", r.URL.Query().Get("limit"))
			_, _ = fmt.Fprint(w, payments(r.URL.Query().Get("offset")))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return paymentclient.New(srv.URL, 2*time.Second)
}

func TestPayments_FindsTheAccountOfTheCustomerThenItsPayments(t *testing.T) {
	bill := "6f1c1d1e-0000-4000-8000-000000000001"
	c := serve(t, `[{"id":"`+accountID+`","relatedParty":[{"id":"c 1&x","role":"customer"}]}]`, func(string) string {
		return "[" + strings.Join([]string{
			payment("p1", "done", "saga-1", "119.98", ""),
			payment("p2", "declined", "saga-2", "5", ""),
			payment("p3", "done", "key-3", "0.05", bill),
			payment("p4", "refunded", "saga-4", "1200", ""),
		}, ",") + "]"
	})

	got, err := c.Payments(context.Background(), "c 1&x")

	require.NoError(t, err)
	assert.Equal(t, []domain.Payment{
		{ID: "p1", CorrelatorID: "saga-1", Status: "done", Currency: "EUR", Amount: 11998},
		{ID: "p2", CorrelatorID: "saga-2", Status: "declined", Currency: "EUR", Amount: 500},
		{ID: "p3", CorrelatorID: "key-3", Status: "done", Currency: "EUR", Amount: 5, BillID: bill},
		{ID: "p4", CorrelatorID: "saga-4", Status: "refunded", Currency: "EUR", Amount: 120000},
	}, got, "the amounts are exact cents, the bill is the payment item's reference")
}

// A customer with no account has no payments: nothing was ever captured for it, which is not an
// outage (the bill run then holds its recurring charges instead of calling them paid).
func TestPayments_ACustomerWithoutAnAccountHasNoPayments(t *testing.T) {
	asked := false
	c := serve(t, `[]`, func(string) string { asked = true; return "[]" })

	got, err := c.Payments(context.Background(), "c 1&x")

	require.NoError(t, err)
	assert.Empty(t, got)
	assert.False(t, asked, "no account, no payment list")
}

// Account Payment keeps one account per customer today, but the lookup lists the accounts of the
// related party: every one of them is read, so the payments of a second account are never ignored.
func TestPayments_ReadsThePaymentsOfEveryAccountOfTheCustomer(t *testing.T) {
	other := "22222222-2222-4222-8222-222222222222"
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if strings.HasSuffix(r.URL.Path, "billingAccount") {
			assert.Equal(t, "500", q.Get("limit"), "the accounts are read in one page, not just the first")
			_, _ = fmt.Fprint(w, `[{"id":"`+accountID+`"},{"id":"`+other+`"}]`)
			return
		}
		asked = append(asked, q.Get("account.id")+"@"+q.Get("offset"))
		switch q.Get("account.id") {
		case accountID:
			items := make([]string, 500)
			for i := range items {
				items[i] = payment(fmt.Sprintf("a%d", i), "done", fmt.Sprintf("s%d", i), "1.00", "")
			}
			if q.Get("offset") == "0" {
				_, _ = fmt.Fprint(w, "["+strings.Join(items, ",")+"]")
				return
			}
			_, _ = fmt.Fprint(w, "["+payment("a500", "done", "s500", "1.00", "")+"]")
		case other:
			_, _ = fmt.Fprint(w, "["+payment("b1", "done", "saga-b", "7.50", "")+"]")
		default:
			t.Errorf("unexpected account %s", q.Get("account.id"))
		}
	}))
	defer srv.Close()

	got, err := paymentclient.New(srv.URL, 2*time.Second).Payments(context.Background(), "c1")

	require.NoError(t, err)
	require.Len(t, got, 502)
	assert.Equal(t, domain.Payment{ID: "b1", CorrelatorID: "saga-b", Status: "done", Currency: "EUR", Amount: 750}, got[501], "the second account's payment is read")
	assert.Equal(t, []string{accountID + "@0", accountID + "@500", other + "@0"}, asked, "each account is paged from its own offset 0")
}

func TestPayments_ReadsEveryPageAndPassesTheCorrelationId(t *testing.T) {
	var offsets []string
	page := func(n int, from int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = payment(fmt.Sprintf("p%d", from+i), "done", fmt.Sprintf("s%d", from+i), "1.00", "")
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "corr-1", r.Header.Get(rabbitmq.HeaderCorrelationID))
		if strings.HasSuffix(r.URL.Path, "billingAccount") {
			_, _ = fmt.Fprint(w, `[{"id":"`+accountID+`"}]`)
			return
		}
		offsets = append(offsets, r.URL.Query().Get("offset"))
		if r.URL.Query().Get("offset") == "0" {
			_, _ = fmt.Fprint(w, page(500, 0))
			return
		}
		_, _ = fmt.Fprint(w, page(3, 500))
	}))
	defer srv.Close()

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-1")
	got, err := paymentclient.New(srv.URL, 2*time.Second).Payments(ctx, "c1")

	require.NoError(t, err)
	assert.Len(t, got, 503)
	assert.Equal(t, []string{"0", "500"}, offsets)
}

func TestPayments_Failures(t *testing.T) {
	account := `[{"id":"` + accountID + `"}]`
	cases := map[string]http.HandlerFunc{
		"account status": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"account not a list": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, "{}")
		},
		"payment status": func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "billingAccount") {
				_, _ = fmt.Fprint(w, account)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		},
		"payments not a list": func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "billingAccount") {
				_, _ = fmt.Fprint(w, account)
				return
			}
			_, _ = fmt.Fprint(w, "{}")
		},
	}
	for _, bad := range []string{"1.234", "abc", "-5.00", "1e2"} {
		bad := bad
		cases["amount "+bad] = func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "billingAccount") {
				_, _ = fmt.Fprint(w, account)
				return
			}
			_, _ = fmt.Fprintf(w, "[%s]", strings.Replace(payment("p1", "done", "s", "1", ""), `"amount":{"unit":"EUR","value":1}`, `"amount":{"unit":"EUR","value":`+bad+`}`, 1))
		}
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			_, err := paymentclient.New(srv.URL, 2*time.Second).Payments(context.Background(), "c1")
			assert.ErrorIs(t, err, domain.ErrPaymentsUnavailable)
		})
	}

	t.Run("too many", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "billingAccount") {
				_, _ = fmt.Fprint(w, account)
				return
			}
			items := make([]string, 500)
			for i := range items {
				items[i] = `{"id":"x","status":"done","amount":{"unit":"EUR","value":1}}`
			}
			_, _ = fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
		}))
		defer srv.Close()
		_, err := paymentclient.New(srv.URL, 2*time.Second).Payments(context.Background(), "c1")
		assert.ErrorIs(t, err, domain.ErrPaymentsUnavailable)
		assert.ErrorContains(t, err, "more than")
	})
	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		_, err := paymentclient.New(url, time.Second).Payments(context.Background(), "c1")
		assert.ErrorIs(t, err, domain.ErrPaymentsUnavailable)
	})
	t.Run("bad base url", func(t *testing.T) {
		_, err := paymentclient.New("http://bad host", time.Second).Payments(context.Background(), "c1")
		assert.ErrorIs(t, err, domain.ErrPaymentsUnavailable)
	})
}
