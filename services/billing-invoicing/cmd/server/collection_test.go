package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/billing-invoicing/internal/adapter/collectionclient"
	"tmf/services/billing-invoicing/internal/core/domain"
)

const (
	declineBy = "decline"
	loseReply = "lose"
	hangReply = "hang"
	noMethod  = "nomethod"
	downReply = "unavailable"
	// The consent refusals of Account Payment: nothing is captured.
	noConsentReply        = "noConsent"
	consentWithdrawnReply = "consentWithdrawn"
	consentAfterBillReply = "consentAfterBill"
)

// collectingAP is Account Payment as the collection sees it: the read APIs of fakeAccountPayment plus
// the billCollection operation, with the properties of the real one that matter here. It needs the
// service's bearer token with payment:collect:any, charges a bill once per bill id (a repeat gets
// the stored payment, exactly as the real operation does under its payment lock), and puts the
// captured payment on the customer's account naming the bill, so Billing can allocate it. How it
// answers is scripted per bill by mode.
type collectingAP struct {
	*fakeAccountPayment
	mu       sync.Mutex
	requests map[string]int            // bill -> requests received
	captures map[string]int            // bill -> times the money was taken
	stored   map[string]map[string]any // bill -> its payment
	amounts  map[string]string         // bill -> the amount asked
	issued   map[string]string         // bill -> the issue time the request carried
	refused  int
	inflight int // handlers still running: a late one may still write the maps
	// mode says how to answer the n-th request (1 first) for the bill: "" captures and answers,
	// declineBy declines, noMethod refuses (no payment method on file), loseReply captures and
	// drops the connection without answering (a response lost on the way), hangReply captures
	// and then never answers until the caller gives up, downReply answers 503 and captures nothing.
	mode func(bill string, n int) string
}

func newCollectingAP() *collectingAP {
	return &collectingAP{fakeAccountPayment: &fakeAccountPayment{}, requests: map[string]int{}, captures: map[string]int{},
		stored: map[string]map[string]any{}, amounts: map[string]string{}, issued: map[string]string{}}
}

func (c *collectingAP) count(m map[string]int, bill string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return m[bill]
}

// text reads one of the string maps (amounts, issued) under the lock.
func (c *collectingAP) text(m map[string]string, bill string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return m[bill]
}

func (c *collectingAP) refusedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refused
}

// settle waits until no request is being handled, so what the test reads next is final: a handler
// that is still running when a test asserts (a late retry, a reply still being written) would otherwise
// write the maps after the read. The locked accessors are not the only safeguard; this makes the read
// deterministic. The replica must have nothing more to ask, which the callers' own waits ensure.
func (c *collectingAP) settle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.inflight == 0
	}, 5*time.Second, 5*time.Millisecond, "a request to Account Payment never ended")
}

func (c *collectingAP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.inflight++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.inflight--
		c.mu.Unlock()
	}()
	c.serve(w, r)
}

func (c *collectingAP) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != collectionclient.Path {
		c.fakeAccountPayment.ServeHTTP(w, r)
		return
	}
	authn, _ := apiauth.New(testIssuer.Config())
	p, err := authn.Authenticate(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil || !p.HasScope("payment:collect:any") {
		c.mu.Lock()
		c.refused++
		c.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body struct {
		CustomerID string `json:"customerId"`
		Bill       struct {
			ID string `json:"id"`
		} `json:"bill"`
		BillIssuedAt string `json:"billIssuedAt"`
		Amount       struct {
			Unit  string      `json:"unit"`
			Value json.Number `json:"value"`
		} `json:"amount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	bill := body.Bill.ID
	c.mu.Lock()
	c.requests[bill]++
	n := c.requests[bill]
	c.amounts[bill] = body.Amount.Value.String()
	c.issued[bill] = body.BillIssuedAt
	mode := ""
	if c.mode != nil {
		mode = c.mode(bill, n)
	}
	if p, ok := c.stored[bill]; ok {
		c.mu.Unlock()
		writeJSON(w, http.StatusOK, p)
		return
	}
	if mode == downReply {
		c.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if mode == noConsentReply || mode == consentWithdrawnReply || mode == consentAfterBillReply {
		c.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"` + mode + `"}`))
		return
	}
	if mode == noMethod {
		c.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"noPaymentMethod"}`))
		return
	}
	amount, _ := strconv.ParseFloat(body.Amount.Value.String(), 64)
	pay := payment("bill-"+bill, "done", amount, bill)
	if mode == declineBy {
		pay["status"], pay["statusReason"] = "declined", "InsufficientFunds"
	} else {
		c.captures[bill]++
	}
	c.stored[bill] = pay
	c.mu.Unlock()
	c.add(body.CustomerID, pay)
	switch mode {
	case loseReply:
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		_ = conn.Close()
	case hangReply:
		<-r.Context().Done()
	default:
		writeJSON(w, http.StatusCreated, pay)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fastCollection makes the workers look every 20 ms, retries wait 50 ms and a claim's lease is the
// given one, for the test; collection is switched on (it is off unless BILL_COLLECTION_ENABLED says so).
func fastCollection(t *testing.T, lease time.Duration) map[string]string {
	t.Helper()
	oldLease, oldBackoff := collectionLease, collectionBackoff
	collectionLease = lease
	collectionBackoff = func(int) time.Duration { return 50 * time.Millisecond }
	t.Cleanup(func() { collectionLease, collectionBackoff = oldLease, oldBackoff })
	return map[string]string{"BILL_COLLECTION_ENABLED": "true", "BILL_COLLECTION_INTERVAL": "20ms"}
}

func billOf(t *testing.T, a api, id string) map[string]any {
	t.Helper()
	code, _, raw := a.do(http.MethodGet, billPath+"/"+id, "")
	require.Equal(t, http.StatusOK, code, string(raw))
	var b map[string]any
	require.NoError(t, json.Unmarshal(raw, &b))
	return b
}

func collectionState(b map[string]any) string {
	c, ok := b["collection"].(map[string]any)
	if !ok {
		return ""
	}
	return c["state"].(string)
}

// waitCollection waits until the bill's collection is in the state and returns the bill.
func waitCollection(t *testing.T, a api, id, state string) map[string]any {
	t.Helper()
	var b map[string]any
	require.Eventually(t, func() bool {
		b = billOf(t, a, id)
		return collectionState(b) == state
	}, 30*time.Second, 25*time.Millisecond, "collection of %s never reached %s (now %q)", id, state, collectionState(b))
	// A bill is read in several queries: read it again now that everything is committed.
	return billOf(t, a, id)
}

// replica starts the service on the database against the stand-ins; env adds or overrides settings.
// Its worker is idle for an hour unless env says otherwise. stop ends it (also done at cleanup).
func replica(t *testing.T, dbURL, ratingURL, apURL string, env map[string]string) (a api, stop func()) {
	t.Helper()
	e := map[string]string{"RATING_URL": ratingURL, "ACCOUNT_PAYMENT_URL": apURL, "HTTP_PORT": testProbePort, "DB_URL": dbURL}
	for k, v := range env {
		e[k] = v
	}
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(e)) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			require.NoError(t, <-done)
		})
	}
	t.Cleanup(stop)
	return api{t: t, base: "http://127.0.0.1:" + port()}, stop
}

func installFeeCharges(at time.Time) map[string][]map[string]any {
	return map[string][]map[string]any{"c1": {
		ratedCharge("recurring", at, 99.98, 20.00, 0.2, "o1", "i1"), // 119.98, paid at checkout
		ratedCharge("oneTime", at, 20.00, 4.00, 0.2, "o1", "i1"),    // the fee of 2 units, 24.00
	}}
}

// feeOnly is the charges of n customers (c1..cn) that owe only a one-time fee: 12.00 each, no order
// payment needed.
func feeOnly(n int, at time.Time) map[string][]map[string]any {
	out := map[string][]map[string]any{}
	for i := 1; i <= n; i++ {
		out[fmt.Sprintf("c%d", i)] = []map[string]any{ratedCharge("oneTime", at, 10.00, 2.00, 0.2, fmt.Sprintf("o%d", i), "i1")}
	}
	return out
}

// issue makes the bill of each account with a replica whose worker is idle, and returns the bills' ids.
func issue(t *testing.T, a api, accounts ...string) []string {
	t.Helper()
	var ids []string
	for _, acc := range accounts {
		code, out := a.run(acc, "")
		require.Equal(t, http.StatusCreated, code, out)
		ids = append(ids, out["customerBill"].([]any)[0].(map[string]any)["id"].(string))
	}
	return ids
}

// The first bill carries the install fee, one fee per unit, and is charged for exactly what is due:
// the recurring period was paid at checkout, so the charge is the fee alone (2 units x 12.00 gross).
// The charge is made as the service itself, once; the payment is allocated to the bill, which is
// settled, with the collection recorded on it.
func TestRun_TheFirstBillIsChargedItsInstallFeePerUnitOnce(t *testing.T) {
	fast := fastCollection(t, time.Minute)
	rs := httptest.NewServer(&fakeRating{charges: installFeeCharges(time.Now().UTC().Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	ap.add("c1", payment("saga-1", "done", 119.98, ""))
	dbURL := newDatabase(t, "inv_collect")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	publishOrderCompleted(t, dbURL, map[string]string{"o1": "saga-1"})

	code, out := idle.run("c1", "")
	require.Equal(t, http.StatusCreated, code, out)
	bill := out["customerBill"].([]any)[0].(map[string]any)
	billID := bill["id"].(string)
	require.Len(t, bill["appliedCustomerBillingRate"], 2)
	assert.Equal(t, 143.98, amountOf(t, bill, "taxIncludedAmount"), "the recurring period and the fee of both units")
	assert.Equal(t, 24.00, amountOf(t, bill, "amountDue"), "the fee for 2 units: nothing of it was paid at checkout")
	assert.Equal(t, "pending", collectionState(bill), "an issued bill waits to be charged")

	replica(t, dbURL, rs.URL, aps.URL, fast)
	settled := waitCollection(t, idle, billID, "collected")
	ap.settle(t)

	assert.Equal(t, 1, ap.count(ap.requests, billID))
	assert.Equal(t, 1, ap.count(ap.captures, billID))
	assert.Equal(t, "24.00", ap.text(ap.amounts, billID), "the amount due, nothing else")
	_, scope := testIssuer.Calls()
	assert.Equal(t, "payment:collect:any", scope, "charged as the service, with the one scope it needs")
	assert.Zero(t, ap.refusedCount())
	assert.Zero(t, amountOf(t, settled, "amountDue"))
	assert.Equal(t, "settled", settled["state"])
	assert.Equal(t, 24.00, amountOf(t, settled, "paidAmount"))
	coll := settled["collection"].(map[string]any)
	assert.Equal(t, 24.00, amountOf(t, coll, "amount"))
	assert.NotEmpty(t, coll["payment"].(map[string]any)["id"])
	assert.Len(t, settled["payment"], 2, "the checkout payment and the collection's")

	// A bill run again bills nothing and never creates a second collection.
	code, run2 := idle.run("c1", "")
	require.Equal(t, http.StatusOK, code, run2)
	assert.Equal(t, "alreadyBilled", run2["state"])
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, 1, ap.count(ap.requests, billID), "a collected bill is not asked again")
}

// Several replicas looking for work at once charge every bill exactly once: each bill is asked of
// Account Payment once, by one replica.
func TestRun_ReplicasChargeEveryBillExactlyOnce(t *testing.T) {
	fast := fastCollection(t, time.Minute)
	const bills = 12
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(bills, time.Now().UTC().Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_replicas")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	var accounts []string
	for i := 1; i <= bills; i++ {
		accounts = append(accounts, fmt.Sprintf("c%d", i))
	}
	ids := issue(t, idle, accounts...)

	for range 4 {
		replica(t, dbURL, rs.URL, aps.URL, fast)
	}
	for _, id := range ids {
		b := waitCollection(t, idle, id, "collected")
		assert.Equal(t, "settled", b["state"])
	}

	for _, id := range ids {
		assert.Equal(t, 1, ap.count(ap.requests, id), "bill %s was asked of Account Payment once", id)
		assert.Equal(t, 1, ap.count(ap.captures, id))
	}
}

// A charge whose answer is lost (the money was taken, the reply never came) is not asked again:
// the retry finds the payment under the bill's key and settles it, so the bill is charged once.
func TestRun_ALostAnswerIsRetriedAndTheBillIsStillChargedOnce(t *testing.T) {
	fast := fastCollection(t, time.Minute)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(1, time.Now().UTC().Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	ap.mode = func(_ string, n int) string {
		if n == 1 {
			return loseReply
		}
		return ""
	}
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_lost")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	id := issue(t, idle, "c1")[0]

	replica(t, dbURL, rs.URL, aps.URL, fast)
	b := waitCollection(t, idle, id, "collected")

	assert.Equal(t, 1, ap.count(ap.requests, id), "the retry found the payment under the bill's key and did not ask again")
	assert.Equal(t, 1, ap.count(ap.captures, id), "charged once")
	assert.Equal(t, "settled", b["state"])
	assert.Equal(t, 2.0, b["collection"].(map[string]any)["attempts"])
}

// A replica that dies in the middle of the charge (the money taken, nothing recorded) leaves its
// claim; when the lease runs out another replica claims it, finds the payment Account Payment
// stored under the bill's key and settles it without asking: charged once, collected once.
func TestRun_ARestartInTheMiddleOfTheChargeDoesNotChargeTwice(t *testing.T) {
	fast := fastCollection(t, 400*time.Millisecond)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(1, time.Now().UTC().Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	ap.mode = func(_ string, n int) string {
		if n == 1 {
			return hangReply
		}
		return ""
	}
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_restart")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	id := issue(t, idle, "c1")[0]

	_, dies := replica(t, dbURL, rs.URL, aps.URL, fast)
	require.Eventually(t, func() bool { return ap.count(ap.captures, id) == 1 }, 30*time.Second, 10*time.Millisecond, "the first replica took the money")
	dies()
	assert.Equal(t, "collecting", collectionState(billOf(t, idle, id)), "it left its claim behind: nothing was recorded")

	replica(t, dbURL, rs.URL, aps.URL, fast)
	b := waitCollection(t, idle, id, "collected")

	assert.Equal(t, 1, ap.count(ap.requests, id), "the new replica found the payment and did not ask again")
	assert.Equal(t, 1, ap.count(ap.captures, id), "charged once across the restart")
	assert.Equal(t, "settled", b["state"])
}

// A failed collection is recorded on the bill with its reason and is not retried: a decline and a
// customer with no payment method are answers, not outages. The bill keeps asking for its money.
func TestRun_AFailedCollectionIsRecordedOnTheBillAndNotRetried(t *testing.T) {
	fast := fastCollection(t, time.Minute)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(2, time.Now().UTC().Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_failed")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	ids := issue(t, idle, "c1", "c2")
	ap.mode = func(bill string, _ int) string {
		if bill == ids[0] {
			return declineBy
		}
		return noMethod
	}

	replica(t, dbURL, rs.URL, aps.URL, fast)
	declined := waitCollection(t, idle, ids[0], "failed")
	missing := waitCollection(t, idle, ids[1], "failed")

	assert.Equal(t, "InsufficientFunds", declined["collection"].(map[string]any)["failureReason"])
	assert.Equal(t, "noPaymentMethod", missing["collection"].(map[string]any)["failureReason"])
	for _, b := range []map[string]any{declined, missing} {
		assert.Equal(t, "new", b["state"], "nothing was paid")
		assert.Equal(t, 12.00, amountOf(t, b, "amountDue"))
	}
	time.Sleep(400 * time.Millisecond)
	ap.settle(t)
	assert.Equal(t, 1, ap.count(ap.requests, ids[0]), "a decline is final")
	assert.Equal(t, 1, ap.count(ap.requests, ids[1]))
}

// Without the customer's consent nothing is charged: the collection is skipped (not failed), its
// reason is on the bill, Account Payment is asked once and the bill's amount due is untouched.
func TestRun_ABillWithoutConsentIsSkippedNotChargedAndNotRetried(t *testing.T) {
	fast := fastCollection(t, time.Minute)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(3, time.Now().UTC().Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_consent")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	ids := issue(t, idle, "c1", "c2", "c3")
	reasons := []string{noConsentReply, consentWithdrawnReply, consentAfterBillReply}
	ap.mode = func(bill string, _ int) string {
		for i, id := range ids {
			if bill == id {
				return reasons[i]
			}
		}
		return ""
	}

	replica(t, dbURL, rs.URL, aps.URL, fast)
	for _, id := range ids {
		waitCollection(t, idle, id, "skipped")
	}
	ap.settle(t)

	for i, id := range ids {
		b := waitCollection(t, idle, id, "skipped")
		assert.Equal(t, reasons[i], b["collection"].(map[string]any)["failureReason"])
		assert.Equal(t, "new", b["state"], "nothing was paid")
		assert.Equal(t, 12.00, amountOf(t, b, "amountDue"))
		shown, err := time.Parse(time.RFC3339, b["billDate"].(string))
		require.NoError(t, err)
		told, err := time.Parse(time.RFC3339Nano, ap.text(ap.issued, id))
		require.NoError(t, err)
		assert.WithinDuration(t, shown, told, time.Second, "Account Payment was told when the bill was issued (the API shows whole seconds)")
	}
	time.Sleep(400 * time.Millisecond)
	ap.settle(t)
	for i, id := range ids {
		assert.Equal(t, 1, ap.count(ap.requests, id), reasons[i]+": asked once, never retried")
		assert.Zero(t, ap.count(ap.captures, id), reasons[i]+": nothing was charged")
	}
}

// Account Payment being down is retried with a backoff and the bill is charged once it is back; if
// it never comes back the failure is recorded after the last attempt.
func TestRun_AnOutageIsRetriedAndGivenUpAtTheLimit(t *testing.T) {
	fast := fastCollection(t, time.Minute)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(2, time.Now().UTC().Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_outage")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	ids := issue(t, idle, "c1", "c2")
	ap.mode = func(bill string, n int) string {
		if bill == ids[0] && n > 3 {
			return ""
		}
		return downReply
	}

	replica(t, dbURL, rs.URL, aps.URL, fast)
	back := waitCollection(t, idle, ids[0], "collected")
	gone := waitCollection(t, idle, ids[1], "failed")

	assert.Equal(t, 4, ap.count(ap.requests, ids[0]))
	assert.Equal(t, 1, ap.count(ap.captures, ids[0]))
	assert.Equal(t, 4.0, back["collection"].(map[string]any)["attempts"])
	assert.Equal(t, domain.MaxCollectionAttempts, ap.count(ap.requests, ids[1]))
	assert.Equal(t, 0, ap.count(ap.captures, ids[1]))
	assert.Equal(t, "collectionUnavailable", gone["collection"].(map[string]any)["failureReason"])
}

// syncBuffer is a log sink that is safe to write from every goroutine of a replica.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog makes the service log to the returned buffer for the test.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	var b syncBuffer
	old := logOutput
	logOutput = &b
	t.Cleanup(func() { logOutput = old })
	return &b
}

// Collection is off unless BILL_COLLECTION_ENABLED is true: a replica that is not told to charge
// never does, however short its interval, the bills still get their pending collection, and the
// log says so at start. The same replica switched on charges the bill.
func TestRun_CollectionIsOffUnlessEnabled(t *testing.T) {
	fast := fastCollection(t, time.Minute)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(1, time.Now().UTC().Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_switch")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	id := issue(t, idle, "c1")[0]

	for name, value := range map[string]string{"unset": "", "false": "false"} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			off := map[string]string{"BILL_COLLECTION_INTERVAL": fast["BILL_COLLECTION_INTERVAL"], "BILL_COLLECTION_ENABLED": value}
			_, stop := replica(t, dbURL, rs.URL, aps.URL, off)
			require.Eventually(t, func() bool { return strings.Contains(logs.String(), "bill collection is disabled") },
				10*time.Second, 10*time.Millisecond)
			time.Sleep(300 * time.Millisecond) // many intervals at 20 ms
			stop()

			assert.Equal(t, "pending", collectionState(billOf(t, idle, id)), "the bill keeps its pending collection")
			assert.Zero(t, ap.count(ap.requests, id), "nothing is charged")
		})
	}

	logs := captureLog(t)
	replica(t, dbURL, rs.URL, aps.URL, fast)
	waitCollection(t, idle, id, "collected")
	assert.Contains(t, logs.String(), "bill collection is enabled")
	assert.Equal(t, 1, ap.count(ap.requests, id))
}

func TestRun_RefusesABillCollectionSwitchThatIsNotABoolean(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"BILL_COLLECTION_ENABLED": "yes please", "DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"}))
	assert.ErrorContains(t, err, "BILL_COLLECTION_ENABLED must be true or false")
	assert.NotContains(t, err.Error(), "connect")
}

// The accessors of the fake read what its handlers write concurrently. Reading them without the lock
// is a data race; this pins it under -race, independent of how the integration tests above happen to
// order their reads (they read after synchronising steps, so removing the locks there is not seen).
func TestCollectingAPAccessorsAreSafeWhileHandlersWrite(t *testing.T) {
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	token := testIssuer.Token(apiauthtest.Claims{Sub: "billing", Scopes: []string{"payment:collect:any"}})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = ap.count(ap.requests, "b")
				_ = ap.text(ap.amounts, "b")
				_ = ap.text(ap.issued, "b")
				_ = ap.refusedCount()
			}
		}
	}()
	var posts sync.WaitGroup
	for i := range 20 {
		posts.Add(1)
		go func() {
			defer posts.Done()
			bearer := token
			if i%2 == 0 {
				bearer = "bad" // a refused request writes the refusal count
			}
			req, _ := http.NewRequest(http.MethodPost, aps.URL+collectionclient.Path,
				strings.NewReader(`{"customerId":"c","bill":{"id":"b"},"billIssuedAt":"2026-12-01T10:00:00Z","amount":{"unit":"EUR","value":1}}`))
			req.Header.Set("Authorization", "Bearer "+bearer)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
	}
	posts.Wait()
	ap.settle(t)
	close(stop)
	wg.Wait()
	assert.Positive(t, ap.count(ap.requests, "b"))
	assert.Positive(t, ap.refusedCount())
}
