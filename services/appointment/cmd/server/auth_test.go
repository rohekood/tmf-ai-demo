package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth/apiauthtest"
)

func TestRun_RefusesToStartWithoutAuthConfiguration(t *testing.T) {
	base := map[string]string{"DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable", "RABBITMQ_URL": brokerURL}
	for name, vars := range map[string]map[string]string{
		"no issuer":          {"AUTH_ISSUER_URL": ""},
		"no audience":        {"AUTH_AUDIENCE": ""},
		"plain http in prod": {"APP_ENV": "production", "APPOINTMENT_WFM_ALLOW_STANDIN": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			for k, v := range vars {
				env[k] = v
			}
			err := run(context.Background(), envOf(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "AUTH_")
			assert.NotContains(t, err.Error(), "connect", "refused before the database is opened")
		})
	}
}

// bearer is the Authorization header of token.
func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func patchAs(tok string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/merge-patch+json"}
}

// bookFor books a slot for customer through the service credential and returns the appointment id
// and the id of its work order.
func bookFor(t *testing.T, base, customer string, start time.Time) (apptID, workOrderID string) {
	t.Helper()
	code, body := call(t, http.MethodPost, base+appts, slotBody(start,
		`,"relatedParty":[{"id":"`+customer+`","role":"customer"}]`))
	require.Equal(t, http.StatusCreated, code, body)
	var out struct {
		ID            string
		RelatedEntity []struct{ ID, Role string }
	}
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	for _, e := range out.RelatedEntity {
		if e.Role == "workOrder" {
			workOrderID = e.ID
		}
	}
	require.NotEmpty(t, workOrderID)
	return out.ID, workOrderID
}

// Over the real service and database: nothing is served without a valid token, a customer sees and
// changes only its own appointments, and only the operator and field roles move a work order.
func TestRun_AuthenticatesAndAuthorisesTheAPI(t *testing.T) {
	addr, stop, done, _ := startRun(t)
	defer func() {
		stop()
		assert.NoError(t, <-done)
	}()
	base := "http://" + addr
	tue := nextTuesday10()
	apptA, woA := bookFor(t, base, "cust-A", tue)
	apptB, _ := bookFor(t, base, "cust-B", tue.Add(2*time.Hour))

	// The probes stay open; everything else needs a token.
	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		code, _ := callAs(t, http.MethodGet, base+p, "", map[string]string{"Authorization": ""})
		assert.Equal(t, http.StatusOK, code, p)
	}
	bad := map[string]string{
		"none":     "",
		"garbage":  "not-a-jwt",
		"forged":   testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: allScopes, BadSignature: true}),
		"expired":  testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: allScopes, TTL: -time.Hour}),
		"audience": testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: allScopes, Audience: "http://other/api"}),
	}
	for name, tok := range bad {
		hdr := map[string]string{"Authorization": ""}
		if tok != "" {
			hdr = bearer(tok)
		}
		for _, r := range [][2]string{
			{http.MethodPost, search}, {http.MethodPost, appts}, {http.MethodGet, appts}, {http.MethodGet, appts + "/" + apptA},
			{http.MethodPatch, appts + "/" + apptA}, {http.MethodGet, orders}, {http.MethodGet, orders + "/" + woA},
			{http.MethodPatch, orders + "/" + woA}, {http.MethodGet, "/tmf-api/workOrderManagement/v4/technician"},
			{http.MethodPut, "/tmf-api/workOrderManagement/v4/technician/TECH-001"}, {http.MethodGet, "/no/such/path"},
		} {
			code, body := callAs(t, r[0], base+r[1], `{"state":"inProgress"}`, hdr)
			assert.Equal(t, http.StatusUnauthorized, code, "%s %s %s: %s", name, r[0], r[1], body)
		}
	}

	cust := func(id string, scopes ...string) map[string]string { return bearer(token("auth0|"+id, id, scopes...)) }

	// A customer lists and reads its own appointments only.
	code, body := callAs(t, http.MethodGet, base+appts, "", cust("cust-A", "appointment:read"))
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, apptA)
	assert.NotContains(t, body, apptB)
	code, _ = callAs(t, http.MethodGet, base+appts+"?relatedParty.id=cust-B", "", cust("cust-A", "appointment:read"))
	assert.Equal(t, http.StatusForbidden, code, "another customer's list is refused")
	code, body = callAs(t, http.MethodGet, base+appts+"/"+apptA, "", cust("cust-A", "appointment:read"))
	assert.Equal(t, http.StatusOK, code, body)
	foreign, _ := callAs(t, http.MethodGet, base+appts+"/"+apptB, "", cust("cust-A", "appointment:read"))
	unknown, _ := callAs(t, http.MethodGet, base+appts+"/00000000-0000-4000-8000-000000000000", "", cust("cust-A", "appointment:read"))
	assert.Equal(t, http.StatusNotFound, foreign)
	assert.Equal(t, foreign, unknown, "a foreign appointment looks like an unknown one")

	// The operator lists every appointment.
	code, body = call(t, http.MethodGet, base+appts, "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, apptA)
	assert.Contains(t, body, apptB)

	// A customer cannot book, nor touch a work order or the technicians, even with a read scope.
	code, _ = callAs(t, http.MethodPost, base+appts, slotBody(tue.AddDate(0, 0, 1), ""), cust("cust-A", "appointment:read", "appointment:update"))
	assert.Equal(t, http.StatusForbidden, code)
	for _, r := range [][2]string{{http.MethodGet, orders}, {http.MethodGet, orders + "/" + woA}, {http.MethodGet, "/tmf-api/workOrderManagement/v4/technician"}} {
		code, _ = callAs(t, r[0], base+r[1], "", cust("cust-A", "appointment:read", "appointment:update"))
		assert.Equal(t, http.StatusForbidden, code, r[1])
	}
	code, body = callAs(t, http.MethodPatch, base+orders+"/"+woA, `{"state":"inProgress"}`,
		patchAs(token("auth0|cust-A", "cust-A", "appointment:read", "appointment:update")))
	assert.Equal(t, http.StatusForbidden, code, body)
	// The work order did not move: only an operator or field role can, and a booking-only service cannot either.
	code, _ = callAs(t, http.MethodPatch, base+orders+"/"+woA, `{"state":"inProgress"}`,
		patchAs(token("svc", "", "appointment:create:any", "appointment:read:any")))
	assert.Equal(t, http.StatusForbidden, code)
	code, body = call(t, http.MethodGet, base+orders+"/"+woA, "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, `"state":"acknowledged"`)

	// A customer cancels its own appointment but not another customer's.
	code, _ = callAs(t, http.MethodPatch, base+appts+"/"+apptB, `{"status":"cancelled"}`, patchAs(token("auth0|cust-A", "cust-A", "appointment:update")))
	assert.Equal(t, http.StatusNotFound, code)
	code, body = call(t, http.MethodGet, base+appts+"/"+apptB, "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, `"status":"confirmed"`, "the foreign cancel changed nothing")
	code, body = callAs(t, http.MethodPatch, base+appts+"/"+apptA, `{"status":"cancelled"}`, patchAs(token("auth0|cust-A", "cust-A", "appointment:update")))
	assert.Equal(t, http.StatusOK, code, body)

	// The field role (workorder:update:any alone) starts a visit once its slot has begun.
	_, woB := bookFor(t, base, "cust-B", tue.AddDate(0, 0, 1).Add(2*time.Hour))
	jumpTo(t, tue.AddDate(0, 0, 1).Add(2*time.Hour))
	code, body = callAs(t, http.MethodPatch, base+orders+"/"+woB, `{"state":"inProgress"}`, patchAs(token("tech-app", "", "workorder:update:any")))
	assert.Equal(t, http.StatusOK, code, body)
}
