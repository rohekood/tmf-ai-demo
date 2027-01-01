package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDunningFromEnv_DefaultsAreThePlaceholderScheduleAndOff(t *testing.T) {
	s, err := dunningFromEnv(envOf(nil))
	require.NoError(t, err)
	assert.False(t, s.enabled, "nothing is chased until an operator turns it on")
	assert.Equal(t, time.Hour, s.interval)
	assert.Equal(t, domain.DefaultDunningPolicy(), s.policy)
}

func TestDunningFromEnv_ReadsEverySetting(t *testing.T) {
	s, err := dunningFromEnv(envOf(map[string]string{
		"DUNNING_ENABLED": "true", "DUNNING_INTERVAL": "5m", "DUNNING_PAYMENT_TERMS_DAYS": "30", "DUNNING_GRACE_DAYS": "0",
		"DUNNING_REMINDER_DAYS": "2, 5,9", "DUNNING_SUSPEND_AFTER_DAYS": "0", "DUNNING_SUSPEND_MIN_AMOUNT": "2500",
	}))
	require.NoError(t, err)
	assert.True(t, s.enabled)
	assert.Equal(t, 5*time.Minute, s.interval)
	assert.Equal(t, domain.DunningPolicy{PaymentTermsDays: 30, ReminderDays: []int{2, 5, 9}, SuspendMinAmount: 2500}, s.policy)

	s, err = dunningFromEnv(envOf(map[string]string{"DUNNING_REMINDER_DAYS": "none"}))
	require.NoError(t, err)
	assert.Empty(t, s.policy.ReminderDays, `"none" is no reminders`)
}

func TestDunningFromEnv_RefusesWhatIsNotASchedule(t *testing.T) {
	for env, want := range map[string]string{
		"DUNNING_ENABLED":            "DUNNING_ENABLED must be true or false",
		"DUNNING_INTERVAL":           "DUNNING_INTERVAL",
		"DUNNING_PAYMENT_TERMS_DAYS": "DUNNING_PAYMENT_TERMS_DAYS",
		"DUNNING_GRACE_DAYS":         "DUNNING_GRACE_DAYS",
		"DUNNING_SUSPEND_AFTER_DAYS": "DUNNING_SUSPEND_AFTER_DAYS",
		"DUNNING_SUSPEND_MIN_AMOUNT": "DUNNING_SUSPEND_MIN_AMOUNT",
		"DUNNING_REMINDER_DAYS":      "DUNNING_REMINDER_DAYS",
	} {
		_, err := dunningFromEnv(envOf(map[string]string{env: "soon"}))
		assert.ErrorContains(t, err, want, env)
	}
	for _, v := range []string{"-1", "4000"} {
		_, err := dunningFromEnv(envOf(map[string]string{"DUNNING_GRACE_DAYS": v}))
		assert.Error(t, err, "grace "+v)
	}
	_, err := dunningFromEnv(envOf(map[string]string{"DUNNING_REMINDER_DAYS": "10,3"}))
	assert.ErrorContains(t, err, "ascending", "a schedule that cannot work is refused at start")
}

func TestRun_RefusesInvalidDunningSettingsBeforeConnecting(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DUNNING_GRACE_DAYS": "later", "DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"}))
	assert.ErrorContains(t, err, "DUNNING_GRACE_DAYS")
	assert.NotContains(t, err.Error(), "connect")
}

const day = 24 * time.Hour

// countEvents is how many events of the key the fake broker received for the bill.
func countEvents(billID, key string) (n int) {
	for _, e := range billEvents(billID) {
		if e.Key == key {
			n++
		}
	}
	return n
}

func dunningOf(t *testing.T, a api, id string) map[string]any {
	t.Helper()
	d, _ := billOf(t, a, id)["dunning"].(map[string]any)
	return d
}

func waitDunning(t *testing.T, a api, id string, ok func(d map[string]any) bool, what string) {
	t.Helper()
	require.Eventually(t, func() bool { return ok(dunningOf(t, a, id)) }, 30*time.Second, 25*time.Millisecond, what)
}

func eventBody(t *testing.T, billID, key string) map[string]any {
	t.Helper()
	for _, e := range billEvents(billID) {
		if e.Key == key {
			var m map[string]any
			require.NoError(t, json.Unmarshal([]byte(e.Body), &m))
			return m
		}
	}
	require.FailNow(t, "no "+key+" event for the bill")
	return nil
}

// An unpaid bill goes through the schedule, each step once: overdue, two reminders, a request to
// suspend. Nothing is charged (collection is off here: the customer has to pay). The customer's
// payment then resolves it, and the resolution says a suspension was asked for so it can be lifted.
func TestRun_AnUnpaidBillIsChasedByTheScheduleAndResolvedWhenPaid(t *testing.T) {
	t0 := time.Now().UTC()
	setTime := setClock(t, t0)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(1, t0.Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_dunning")
	idle, _ := replica(t, dbURL, rs.URL, aps.URL, nil)
	id := issue(t, idle, "c1")[0]
	assert.Nil(t, dunningOf(t, idle, id))

	logs := captureLog(t)
	replica(t, dbURL, rs.URL, aps.URL, map[string]string{"DUNNING_ENABLED": "true", "DUNNING_INTERVAL": "20ms"})
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "dunning is enabled") }, 10*time.Second, 10*time.Millisecond)

	setTime(t0.Add(16 * day))
	time.Sleep(300 * time.Millisecond)
	assert.Nil(t, dunningOf(t, idle, id), "not overdue before the due date plus the grace")

	setTime(t0.Add(18 * day))
	waitDunning(t, idle, id, func(d map[string]any) bool { return d["state"] == "overdue" }, "overdue")
	assert.Equal(t, "new", billOf(t, idle, id)["state"], "the TMF678 state is the bill's own")
	setTime(t0.Add(21 * day))
	waitDunning(t, idle, id, func(d map[string]any) bool { return d["remindersSent"] == 1.0 }, "first reminder")
	setTime(t0.Add(28 * day))
	waitDunning(t, idle, id, func(d map[string]any) bool { return d["remindersSent"] == 2.0 }, "second reminder")
	setTime(t0.Add(48 * day))
	waitDunning(t, idle, id, func(d map[string]any) bool { return d["suspensionRequestedAt"] != nil }, "suspension requested")

	require.Eventually(t, func() bool { return countEvents(id, "evt.bill.suspension.requested") == 1 }, 15*time.Second, 25*time.Millisecond)
	time.Sleep(300 * time.Millisecond) // many passes at 20 ms
	for key, want := range map[string]int{"evt.bill.overdue": 1, "evt.bill.reminder": 2, "evt.bill.suspension.requested": 1, "evt.bill.overdue.resolved": 0} {
		assert.Equal(t, want, countEvents(id, key), key+": once per step however many passes ran")
	}
	assert.Zero(t, ap.count(ap.requests, id), "dunning never charges")
	o := eventBody(t, id, "evt.bill.overdue")
	assert.Equal(t, "c1", o["customerId"])
	assert.Equal(t, "12.00", o["amountDue"])
	assert.NotContains(t, o, "name", "no personal data")

	ap.add("c1", payment("", "done", 12.00, id))
	code, _, raw := idle.do(http.MethodPost, "/tmf-api/customerBillManagement/v4/paymentAllocation", `{"billingAccount":{"id":"c1"}}`)
	require.Equal(t, http.StatusOK, code, string(raw))
	waitDunning(t, idle, id, func(d map[string]any) bool { return d["state"] == "resolved" }, "resolved")
	require.Eventually(t, func() bool { return countEvents(id, "evt.bill.overdue.resolved") == 1 }, 15*time.Second, 25*time.Millisecond)
	r := eventBody(t, id, "evt.bill.overdue.resolved")
	assert.Equal(t, true, r["suspensionRequested"])
	assert.Equal(t, 0.0, r["remainingOverdueBills"])
	assert.Equal(t, "settled", billOf(t, idle, id)["state"])
}

// Dunning is off unless DUNNING_ENABLED is true: a replica that is not told to chase never does.
func TestRun_DunningIsOffUnlessEnabled(t *testing.T) {
	t0 := time.Now().UTC()
	setClock(t, t0.Add(90*day))
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(1, t0.Add(-time.Minute))})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_dunning_off")
	logs := captureLog(t)
	a, _ := replica(t, dbURL, rs.URL, aps.URL, map[string]string{"DUNNING_INTERVAL": "20ms"})
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "dunning is disabled") }, 10*time.Second, 10*time.Millisecond)
	id := issue(t, a, "c1")[0]
	setClock(t, t0.Add(200*day))
	time.Sleep(300 * time.Millisecond)
	assert.Nil(t, dunningOf(t, a, id), "a bill 200 days unpaid is left alone")
	assert.Zero(t, countEvents(id, "evt.bill.overdue"))
}
