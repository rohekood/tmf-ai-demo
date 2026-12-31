package handler_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

const (
	apptID    = "11111111-1111-4111-8111-111111111111"
	woID      = "22222222-2222-4222-8222-222222222222"
	validFor  = `{"validFor":{"startDateTime":"2026-12-30T10:00:00Z","endDateTime":"2026-12-30T12:00:00Z"}}`
	techAdmin = "/tmf-api/workOrderManagement/v4/technician"
)

type route struct{ method, path, body string }

// every route of the API, with a body valid enough to pass validation if the auth check let it through.
var routes = []route{
	{http.MethodPost, searchPath, `{}`},
	{http.MethodPost, apptPath, validFor},
	{http.MethodGet, apptPath, ""},
	{http.MethodGet, apptPath + "/" + apptID, ""},
	{http.MethodPatch, apptPath + "/" + apptID, `{"status":"cancelled"}`},
	{http.MethodGet, woPath, ""},
	{http.MethodGet, woPath + "/" + woID, ""},
	{http.MethodPatch, woPath + "/" + woID, `{"state":"completed"}`},
	{http.MethodGet, techAdmin, ""},
	{http.MethodPost, techAdmin, `{"id":"TECH-9","name":"n"}`},
	{http.MethodGet, techAdmin + "/TECH-009", ""},
	{http.MethodPut, techAdmin + "/TECH-009", `{"name":"n"}`},
	{http.MethodGet, "/no/such/path", ""},
}

func newSvc() *fakeService {
	return &fakeService{appt: sampleAppt(), wo: sampleWO(), tech: sampleTech(), appts: []*domain.Appointment{sampleAppt()}}
}

func TestEveryRouteRefusesARequestWithoutAValidToken(t *testing.T) {
	for _, tok := range []string{"", "forged", "Operator"} {
		for _, r := range routes {
			svc := newSvc()
			rec := serveAs(t, svc, tok, r.method, r.path, r.body, "Content-Type", "application/json")
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s %s", tok, r.method, r.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Bearer")
			assert.Empty(t, svc.gotID, "the service was never called")
			assert.False(t, svc.cancelled)
		}
	}
	// A non-bearer scheme is no token either.
	rec := serve(t, newSvc(), http.MethodGet, apptPath, "", "Authorization", "Basic b3BlcmF0b3I6eA==")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAnAuthenticatedCallerWithoutTheScopeIsForbidden(t *testing.T) {
	// Who may call which route: operator may all; the others only what their scopes name.
	allowed := map[string]map[string]bool{
		"no-scope": {},
		"field": {
			http.MethodGet + " " + woPath: true, http.MethodGet + " " + woPath + "/" + woID: true,
			http.MethodPatch + " " + woPath + "/" + woID: true,
		},
		"booking-svc": {
			http.MethodPost + " " + searchPath: true, http.MethodPost + " " + apptPath: true,
			http.MethodGet + " " + apptPath: true, http.MethodGet + " " + apptPath + "/" + apptID: true,
		},
		"customer-read": {
			http.MethodPost + " " + searchPath: true,
			http.MethodGet + " " + apptPath:    true, http.MethodGet + " " + apptPath + "/" + apptID: true,
		},
	}
	for tok, ok := range allowed {
		for _, r := range routes {
			if r.path == "/no/such/path" {
				continue
			}
			svc := newSvc()
			rec := serveAs(t, svc, tok, r.method, r.path, r.body, "Content-Type", "application/json")
			if ok[r.method+" "+r.path] {
				assert.NotEqual(t, http.StatusForbidden, rec.Code, "%s %s %s", tok, r.method, r.path)
				continue
			}
			assertError(t, rec, http.StatusForbidden, "forbidden")
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`, "%s %s", r.method, r.path)
			assert.Empty(t, svc.gotID, "%s %s %s: the service was never called", tok, r.method, r.path)
			assert.False(t, svc.cancelled)
			assert.True(t, svc.gotBooking.Start.IsZero() && svc.gotTech.ID == "")
		}
	}
}

func TestAWorkOrderViewerReadsButDoesNotMove(t *testing.T) {
	svc := newSvc()
	require.Equal(t, http.StatusOK, serveAs(t, svc, "wo-reader", http.MethodGet, woPath+"/"+woID, "").Code)
	require.Equal(t, http.StatusOK, serveAs(t, svc, "wo-reader", http.MethodGet, woPath, "").Code)
	assertError(t, serveAs(t, svc, "wo-reader", http.MethodPatch, woPath+"/"+woID, `{"state":"completed"}`, "Content-Type", "application/json"), 403, "forbidden")
	assert.Empty(t, svc.gotState)
}

func TestAnEmptyScopeEntryGrantsNothing(t *testing.T) {
	for _, r := range routes[:len(routes)-1] {
		assertError(t, serveAs(t, newSvc(), "empty-scope", r.method, r.path, r.body, "Content-Type", "application/json"), 403, "forbidden")
	}
}

func TestACustomerScopeNeedsTheCustomerClaim(t *testing.T) {
	for _, r := range []route{routes[0], routes[2], routes[3], routes[4]} {
		rec := serveAs(t, newSvc(), "no-customer", r.method, r.path, r.body, "Content-Type", "application/json")
		assertError(t, rec, http.StatusForbidden, "forbidden")
	}
}

func TestOnlyTheOperatorAndFieldRolesPatchAWorkOrder(t *testing.T) {
	patch := []string{"Content-Type", "application/merge-patch+json"}
	for _, tok := range []string{"customer", "customer-upper", "customer-2", "customer-read", "booking-svc", "no-scope", "no-customer", "wo-reader", "empty-scope"} {
		for _, body := range []string{`{"state":"completed"}`, `{"relatedParty":[{"id":"TECH-002","role":"technician"}]}`, `{`} {
			svc := newSvc()
			rec := serveAs(t, svc, tok, http.MethodPatch, woPath+"/"+woID, body, patch...)
			assertError(t, rec, http.StatusForbidden, "forbidden")
			assert.Empty(t, svc.gotState+svc.gotAssigned, "nothing changed")
		}
	}
	for _, tok := range []string{"operator", "field"} {
		svc := newSvc()
		rec := serveAs(t, svc, tok, http.MethodPatch, woPath+"/"+woID, `{"state":"inProgress"}`, patch...)
		require.Equal(t, http.StatusOK, rec.Code, tok)
		assert.Equal(t, "inProgress", svc.gotState)
		rec = serveAs(t, svc, tok, http.MethodPatch, woPath+"/"+woID, `{"relatedParty":[{"id":"TECH-002","role":"technician"}]}`, patch...)
		require.Equal(t, http.StatusOK, rec.Code, tok)
		assert.Equal(t, "TECH-002", svc.gotAssigned)
	}
	// The scope is checked before the media type, the id and the body.
	assertError(t, serveAs(t, newSvc(), "customer", http.MethodPatch, woPath+"/abc", `{`, "Content-Type", "text/plain"), 403, "forbidden")
}

func TestACustomerSeesOnlyItsOwnAppointments(t *testing.T) {
	foreign := sampleAppt()
	foreign.CustomerID = "cust-2"
	noCustomer := sampleAppt()
	noCustomer.CustomerID = ""

	// Own: served.
	svc := newSvc()
	rec := serveAs(t, svc, "customer", http.MethodGet, apptPath+"/"+apptID, "")
	require.Equal(t, http.StatusOK, rec.Code)

	// Another customer's, one without a customer, and an unknown id answer the same 404.
	var bodies []string
	for _, svc := range []*fakeService{{appt: foreign}, {appt: noCustomer}, {err: domain.ErrNotFound}} {
		rec := serveAs(t, svc, "customer", http.MethodGet, apptPath+"/"+apptID, "")
		assertError(t, rec, http.StatusNotFound, "notFound")
		bodies = append(bodies, rec.Body.String())
	}
	assert.Equal(t, bodies[0], bodies[1])
	assert.Equal(t, bodies[0], bodies[2])
	// A service failure is still a 500 for the customer.
	assertError(t, serveAs(t, &fakeService{err: assert.AnError}, "customer", http.MethodGet, apptPath+"/"+apptID, ""), 500, "internalError")
	// The operator reads any.
	require.Equal(t, http.StatusOK, serveAs(t, &fakeService{appt: foreign}, "operator", http.MethodGet, apptPath+"/"+apptID, "").Code)
}

// The owner of an appointment is matched in the canonical form of the customer id, the form it is
// stored in (PERSONAL_DATA.md 4.13): a token that spells the id another way still owns it, and
// lists by it.
func TestTheCustomerIsMatchedByItsCanonicalId(t *testing.T) {
	const lower, upper = "0a1b2c3d-0000-4000-8000-abcdef012345", "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	own := sampleAppt()
	own.CustomerID = lower
	rec := serveAs(t, &fakeService{appt: own}, "customer-upper", http.MethodGet, apptPath+"/"+apptID, "")
	require.Equal(t, http.StatusOK, rec.Code)

	svc := newSvc()
	require.Equal(t, http.StatusOK, serveAs(t, svc, "customer-upper", http.MethodGet, apptPath, "").Code)
	assert.Equal(t, lower, svc.gotAppts.CustomerID)
	svc = newSvc()
	require.Equal(t, http.StatusOK, serveAs(t, svc, "customer-upper", http.MethodGet, apptPath+"?relatedParty.id="+upper, "").Code)
	assert.Equal(t, lower, svc.gotAppts.CustomerID)
	svc = newSvc()
	assertError(t, serveAs(t, svc, "customer", http.MethodGet, apptPath+"?relatedParty.id="+upper, ""), 403, "forbidden")
}

func TestTheAppointmentListIsLimitedToTheCustomer(t *testing.T) {
	// The filter is implied for a customer, whatever else it asks.
	svc := newSvc()
	require.Equal(t, http.StatusOK, serveAs(t, svc, "customer", http.MethodGet, apptPath+"?relatedEntity.id=ord-9", "").Code)
	assert.Equal(t, ports.AppointmentFilter{OrderID: "ord-9", CustomerID: "cust-1", Limit: 100}, svc.gotAppts)
	// Naming itself is fine; naming another customer is refused before the service is asked.
	svc = newSvc()
	require.Equal(t, http.StatusOK, serveAs(t, svc, "customer", http.MethodGet, apptPath+"?relatedParty.id=cust-1", "").Code)
	assert.Equal(t, "cust-1", svc.gotAppts.CustomerID)
	svc = newSvc()
	assertError(t, serveAs(t, svc, "customer", http.MethodGet, apptPath+"?relatedParty.id=cust-2", ""), 403, "forbidden")
	assert.Equal(t, ports.AppointmentFilter{}, svc.gotAppts)
	// An empty filter is never "everyone", for a customer or an operator.
	for _, tok := range []string{"customer", "operator"} {
		svc = newSvc()
		assertError(t, serveAs(t, svc, tok, http.MethodGet, apptPath+"?relatedParty.id=", ""), 400, "badRequest")
		assert.Equal(t, ports.AppointmentFilter{}, svc.gotAppts)
	}
	// The operator may list all or one customer's.
	svc = newSvc()
	require.Equal(t, http.StatusOK, serveAs(t, svc, "operator", http.MethodGet, apptPath, "").Code)
	assert.Empty(t, svc.gotAppts.CustomerID)
	require.Equal(t, http.StatusOK, serveAs(t, svc, "operator", http.MethodGet, apptPath+"?relatedParty.id=cust-2", "").Code)
	assert.Equal(t, "cust-2", svc.gotAppts.CustomerID)
}

func TestACustomerChangesOnlyItsOwnAppointment(t *testing.T) {
	foreign := sampleAppt()
	foreign.CustomerID = "cust-2"
	patch := []string{"Content-Type", "application/merge-patch+json"}

	svc := newSvc()
	rec := serveAs(t, svc, "customer", http.MethodPatch, apptPath+"/"+apptID, `{"status":"cancelled"}`, patch...)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, svc.cancelled)
	rec = serveAs(t, svc, "customer", http.MethodPatch, apptPath+"/"+apptID, validFor, patch...)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, apptID, svc.gotID)

	// Another customer's appointment is a 404 and is left alone, whatever the body.
	for _, body := range []string{`{"status":"cancelled"}`, validFor, `{`} {
		svc = &fakeService{appt: foreign}
		assertError(t, serveAs(t, svc, "customer", http.MethodPatch, apptPath+"/"+apptID, body, patch...), 404, "notFound")
		assert.False(t, svc.cancelled)
		assert.Equal(t, ports.RescheduleRequest{}, svc.gotResched)
	}
	// A reschedule that names a technician needs the operator scope.
	withTech := `{"validFor":{"startDateTime":"2026-12-30T10:00:00Z","endDateTime":"2026-12-30T12:00:00Z"},"relatedParty":[{"id":"TECH-002","role":"technician"}]}`
	svc = newSvc()
	assertError(t, serveAs(t, svc, "customer", http.MethodPatch, apptPath+"/"+apptID, withTech, patch...), 403, "forbidden")
	assert.Equal(t, ports.RescheduleRequest{}, svc.gotResched)
	// ...a customer party entry is not a technician...
	svc = newSvc()
	rec = serveAs(t, svc, "customer", http.MethodPatch, apptPath+"/"+apptID,
		strings.Replace(withTech, `"role":"technician"`, `"role":"customer"`, 1), patch...)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, svc.gotResched.TechnicianID)
	// ...and the operator may choose one, and change any customer's appointment.
	svc = &fakeService{appt: foreign}
	require.Equal(t, http.StatusOK, serveAs(t, svc, "operator", http.MethodPatch, apptPath+"/"+apptID, withTech, patch...).Code)
	assert.Equal(t, "TECH-002", svc.gotResched.TechnicianID)
	// A read-only customer token cannot change anything.
	assertError(t, serveAs(t, newSvc(), "customer-read", http.MethodPatch, apptPath+"/"+apptID, `{"status":"cancelled"}`, patch...), 403, "forbidden")
	// A malformed id is a 404 before the service is read, and a missing record for a customer is too.
	svc = newSvc()
	assertError(t, serveAs(t, svc, "customer", http.MethodPatch, apptPath+"/abc", `{}`, patch...), 404, "notFound")
	assert.Empty(t, svc.gotID)
	assertError(t, serveAs(t, &fakeService{err: domain.ErrNotFound}, "customer", http.MethodPatch, apptPath+"/"+apptID, `{}`, patch...), 404, "notFound")
}

func TestACustomerCannotBookDirectly(t *testing.T) {
	svc := newSvc()
	assertError(t, serveAs(t, svc, "customer", http.MethodPost, apptPath,
		`{"validFor":{"startDateTime":"2026-12-30T10:00:00Z","endDateTime":"2026-12-30T12:00:00Z"},"relatedParty":[{"id":"cust-1","role":"customer"}]}`), 403, "forbidden")
	assert.True(t, svc.gotBooking.Start.IsZero())
}
