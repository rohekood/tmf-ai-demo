package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const (
	apptOrderState = `"state":"completed"`
	apptOrder      = `{"id":"` + orderID + `",` + apptOrderState + `,"relatedParty":[{"id":"cust-1","role":"customer"}]}`
	apptStart      = "2026-12-28T08:00:00Z"
	apptEnd        = "2026-12-28T10:00:00Z"
	apptBookBody   = `{"startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `","city":"Tallinn","postcode":"10111"}`
	searchReply    = `{"availableTimeSlot":[{"validFor":{"startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `"}},` +
		`{"validFor":{"startDateTime":"2026-12-28T10:00:00Z","endDateTime":"2026-12-28T12:00:00Z"}}],"relatedPlace":{"city":"Tallinn"}}`
	createdReply = `{"id":"appt-1","status":"confirmed","validFor":{"startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `"},` +
		`"relatedParty":[{"id":"TECH-001","role":"technician"},{"id":"cust-1","role":"customer"}],"relatedPlace":{"city":"Tallinn","postcode":"10111"}}`
)

// appointmentStub answers like services/appointment and records what it was asked.
type appointmentStub struct {
	srv                      *httptest.Server
	searchStatus, listStatus int
	bookStatus, patchStatus  int
	search, list, book       string
	patch                    string
	requests                 []string
	bodies                   []string
}

func newAppointmentStub(t *testing.T) *appointmentStub {
	t.Helper()
	s := &appointmentStub{searchStatus: 200, listStatus: 200, bookStatus: 201, patchStatus: 200, search: searchReply, list: `[]`, book: createdReply, patch: createdReply}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.requests = append(s.requests, r.Method+" "+r.URL.RequestURI())
		s.bodies = append(s.bodies, string(raw))
		status, body := s.bookStatus, s.book
		switch {
		case strings.HasSuffix(r.URL.Path, "/searchTimeSlot"):
			status, body = s.searchStatus, s.search
		case r.Method == http.MethodGet:
			status, body = s.listStatus, s.list
		case r.Method == http.MethodPatch:
			status, body = s.patchStatus, s.patch
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

type apptEnv struct {
	mux  *http.ServeMux
	om   *inventoryStub
	appt *appointmentStub
}

func newApptEnv(t *testing.T, orderStatus int, order string) *apptEnv {
	t.Helper()
	e := &apptEnv{om: newInventoryStub(t, orderStatus, order), appt: newAppointmentStub(t)}
	e.mux = apptMux(readyCustomer(), e.om.srv.URL, e.appt.srv.URL)
	return e
}

func apptMux(rec *callRecorder, omURL, apptURL string) *http.ServeMux {
	orders := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: rec.handle})
	orders.Enable(omURL)
	orders.SetTokenSource(stubTokens{token: "om-token"})
	h := NewMeAppointmentHandler(orders)
	h.Enable(apptURL)
	h.SetTokenSource(stubTokens{token: "appt-token"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

func call(mux *http.ServeMux, method, path, body, email string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if email != "" {
		req = withEmail(req, email)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

const apptPath = "/api/me/orders/" + orderID + "/appointment"

func TestAppointmentSlots_OwnerSeesTheFreeSlotsAndNothingElse(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)

	rr := call(e.mux, "POST", apptPath+"/slots", `{"city":"Tallinn","postcode":"10111"}`, "user@example.com")

	if rr.Code != 200 {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	want := `{"slots":[{"startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `"},{"startDateTime":"2026-12-28T10:00:00Z","endDateTime":"2026-12-28T12:00:00Z"}]}`
	if got := strings.TrimSpace(rr.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	if len(e.appt.requests) != 2 || e.appt.requests[1] != "POST /tmf-api/appointment/v4/searchTimeSlot" {
		t.Fatalf("upstream = %v", e.appt.requests)
	}
	if e.appt.bodies[1] != `{"relatedPlace":{"city":"Tallinn","postcode":"10111"}}` {
		t.Errorf("search body = %s", e.appt.bodies[1])
	}
}

// A reschedule search is for the booked place: whatever the customer types (or mistypes) is ignored.
func TestAppointmentSlots_WithALiveAppointmentSearchTheBookedPlaceNotTheTypedOne(t *testing.T) {
	for name, typed := range map[string]string{"another city": `{"city":"Tartu","postcode":"50090"}`, "nothing": `{}`, "no body": ""} {
		e := liveEnv(t)

		rr := call(e.mux, "POST", apptPath+"/slots", typed, "user@example.com")

		if rr.Code != 200 {
			t.Fatalf("%s: got %d %q", name, rr.Code, rr.Body.String())
		}
		if got := e.appt.bodies[len(e.appt.bodies)-1]; got != `{"relatedPlace":{"city":"Tallinn","postcode":"10111"}}` {
			t.Errorf("%s: search body = %s, want the booked place", name, got)
		}
	}
	// A cancelled appointment is not live: the typed area applies to the new booking.
	e := newApptEnv(t, 200, apptOrder)
	e.appt.list = `[{"id":"old","status":"cancelled","relatedPlace":{"city":"Tallinn"}}]`
	call(e.mux, "POST", apptPath+"/slots", `{"city":"Tartu"}`, "user@example.com")
	if got := e.appt.bodies[len(e.appt.bodies)-1]; got != `{"relatedPlace":{"city":"Tartu"}}` {
		t.Errorf("cancelled: search body = %s", got)
	}
	// An upstream failure reading the appointments is a 502.
	e = newApptEnv(t, 200, apptOrder)
	e.appt.listStatus = 500
	if rr := call(e.mux, "POST", apptPath+"/slots", `{}`, "user@example.com"); rr.Code != 502 {
		t.Errorf("list failure: %d, want 502", rr.Code)
	}
}

func TestAppointmentSlots_NoAreaAndNoBodySearchEverywhere(t *testing.T) {
	for name, body := range map[string]string{"empty body": "", "no area": `{}`, "blank area": `{"city":"","postcode":""}`} {
		e := newApptEnv(t, 200, apptOrder)
		e.appt.search = `{"availableTimeSlot":[]}`

		rr := call(e.mux, "POST", apptPath+"/slots", body, "user@example.com")

		if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"slots":[]}` || e.appt.bodies[1] != `{}` {
			t.Errorf("%s: got %d %q, upstream body %q", name, rr.Code, rr.Body.String(), e.appt.bodies)
		}
	}
	e := newApptEnv(t, 200, apptOrder)
	call(e.mux, "POST", apptPath+"/slots", `{"city":"Tartu"}`, "user@example.com")
	if e.appt.bodies[1] != `{"relatedPlace":{"city":"Tartu"}}` {
		t.Errorf("city only: %s", e.appt.bodies[1])
	}
	e = newApptEnv(t, 200, apptOrder)
	call(e.mux, "POST", apptPath+"/slots", `{"postcode":"50090"}`, "user@example.com")
	if e.appt.bodies[1] != `{"relatedPlace":{"postcode":"50090"}}` {
		t.Errorf("postcode only: %s", e.appt.bodies[1])
	}
}

func TestAppointment_AnotherCustomersOrderIsA404ThatTouchesNothing(t *testing.T) {
	other := `{"id":"x","state":"completed","relatedParty":[{"id":"cust-2","role":"customer"}]}`
	for name, req := range map[string]struct{ method, path, body string }{
		"slots": {"POST", apptPath + "/slots", `{}`},
		"get":   {"GET", apptPath, ""},
		"book":  {"POST", apptPath, apptBookBody},
	} {
		e := newApptEnv(t, 200, other)
		rr := call(e.mux, req.method, req.path, req.body, "user@example.com")
		if rr.Code != 404 || !strings.Contains(rr.Body.String(), "Order not found") || strings.Contains(rr.Body.String(), "cust-2") {
			t.Errorf("%s: got %d %q", name, rr.Code, rr.Body.String())
		}
		if len(e.appt.requests) != 0 {
			t.Errorf("%s: the appointment service was called: %v", name, e.appt.requests)
		}
	}
}

func TestAppointment_UnknownOrderAndACallerWithoutACustomerAre404(t *testing.T) {
	e := newApptEnv(t, 404, `{"code":"notFound"}`)
	if rr := call(e.mux, "GET", apptPath, "", "user@example.com"); rr.Code != 404 {
		t.Errorf("unknown order: %d", rr.Code)
	}
	for name, replies := range map[string]map[string][]byte{
		"no party":    {queryPartySearch: []byte(`[]`)},
		"no customer": {queryPartySearch: []byte(`[{"id":"party-1"}]`), queryCustomerSearch: []byte(`[]`)},
	} {
		om, appt := newInventoryStub(t, 200, apptOrder), newAppointmentStub(t)
		mux := apptMux(&callRecorder{replies: replies}, om.srv.URL, appt.srv.URL)
		rr := call(mux, "POST", apptPath, apptBookBody, "u@example.com")
		if rr.Code != 404 || len(om.got) != 0 || len(appt.requests) != 0 {
			t.Errorf("%s: %d, order management %v, appointment %v", name, rr.Code, om.got, appt.requests)
		}
	}
}

func TestAppointment_RequiresAUUIDAndAVerifiedEmailAndAResolvableCaller(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	if rr := call(e.mux, "GET", "/api/me/orders/not-a-uuid/appointment", "", "u@example.com"); rr.Code != 400 {
		t.Errorf("bad id: %d, want 400", rr.Code)
	}
	if rr := call(e.mux, "GET", apptPath, "", ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("no email: %d, want 401", rr.Code)
	}
	mux := func() *http.ServeMux {
		orders := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
			return nil, errors.New("broker down")
		}})
		orders.Enable(e.om.srv.URL)
		orders.SetTokenSource(stubTokens{token: "t"})
		h := NewMeAppointmentHandler(orders)
		h.Enable(e.appt.srv.URL)
		h.SetTokenSource(stubTokens{token: "t"})
		m := http.NewServeMux()
		h.RegisterRoutes(m)
		return m
	}()
	if rr := call(mux, "GET", apptPath, "", "u@example.com"); rr.Code != 500 {
		t.Errorf("caller resolution failure: %d, want 500", rr.Code)
	}
	if len(e.om.got)+len(e.appt.requests) != 0 {
		t.Errorf("upstream was called: %v %v", e.om.got, e.appt.requests)
	}
}

func TestAppointment_OrderManagementFailuresAreAGeneric502(t *testing.T) {
	for _, status := range []int{500, 401, 204} {
		e := newApptEnv(t, status, `db password leaked`)
		rr := call(e.mux, "GET", apptPath, "", "u@example.com")
		if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "leaked") {
			t.Errorf("order management %d: got %d %q", status, rr.Code, rr.Body.String())
		}
	}
	e := newApptEnv(t, 200, apptOrder)
	url := e.om.srv.URL
	e.om.srv.Close()
	e.mux = apptMux(readyCustomer(), url, e.appt.srv.URL)
	if rr := call(e.mux, "GET", apptPath, "", "u@example.com"); rr.Code != 502 {
		t.Errorf("closed order management: %d, want 502", rr.Code)
	}
}

func TestAppointment_AnOrderWhoseStateTakesNoInstallationIsA409(t *testing.T) {
	for _, state := range []string{"held", "cancelled", "rejected", ""} {
		order := `{"id":"x","state":"` + state + `","relatedParty":[{"id":"cust-1","role":"customer"}]}`
		for name, req := range map[string]struct{ path, body string }{
			"slots": {apptPath + "/slots", `{}`},
			"book":  {apptPath, apptBookBody},
		} {
			e := newApptEnv(t, 200, order)
			rr := call(e.mux, "POST", req.path, req.body, "u@example.com")
			if rr.Code != 409 || len(e.appt.requests) != 0 {
				t.Errorf("%s of a %q order: %d, upstream %v", name, state, rr.Code, e.appt.requests)
			}
		}
	}
	for _, state := range []string{"acknowledged", "inProgress", "completed"} {
		order := `{"id":"x","state":"` + state + `","relatedParty":[{"id":"cust-1","role":"customer"}]}`
		e := newApptEnv(t, 200, order)
		if rr := call(e.mux, "POST", apptPath+"/slots", `{}`, "u@example.com"); rr.Code != 200 {
			t.Errorf("a %s order: %d", state, rr.Code)
		}
	}
}

func TestAppointmentSlots_BadBodiesAndUpstreamFailures(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	long := strings.Repeat("x", 101)
	for name, body := range map[string]string{
		"not JSON": `{`, "city too long": `{"city":"` + long + `"}`, "postcode too long": `{"postcode":"` + long + `"}`,
		"too large": `{"city":"` + strings.Repeat("a", 2<<20) + `"}`,
	} {
		if rr := call(e.mux, "POST", apptPath+"/slots", body, "u@example.com"); rr.Code != 400 {
			t.Errorf("%s: %d, want 400", name, rr.Code)
		}
	}
	if len(e.appt.requests) != 0 {
		t.Errorf("a bad body reached the appointment service: %v", e.appt.requests)
	}

	e.appt.searchStatus = 500
	e.appt.search = `{"city":"Tallinn secret"}`
	rr := call(e.mux, "POST", apptPath+"/slots", `{"city":"Tallinn"}`, "u@example.com")
	if rr.Code != 502 || strings.Contains(rr.Body.String(), "secret") {
		t.Errorf("search failure: %d %q", rr.Code, rr.Body.String())
	}
	e.appt.searchStatus, e.appt.search = 200, `<html>`
	if rr := call(e.mux, "POST", apptPath+"/slots", `{}`, "u@example.com"); rr.Code != 502 {
		t.Errorf("unreadable search reply: %d, want 502", rr.Code)
	}
}

func TestAppointmentGet_ReturnsTheLiveAppointmentOrNull(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)

	rr := call(e.mux, "GET", apptPath, "", "u@example.com")
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"appointment":null}` {
		t.Errorf("none: %d %q", rr.Code, rr.Body.String())
	}
	if want := "GET /tmf-api/appointment/v4/appointment?limit=100&relatedEntity.id=" + orderID; e.appt.requests[0] != want {
		t.Errorf("upstream = %s, want %s", e.appt.requests[0], want)
	}

	e.appt.list = `[{"id":"old","status":"cancelled","validFor":{"startDateTime":"x","endDateTime":"y"}},` + createdReply + `]`
	rr = call(e.mux, "GET", apptPath, "", "u@example.com")
	want := `{"appointment":{"id":"appt-1","status":"confirmed","startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `"}}`
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != want {
		t.Errorf("live: %d %q, want %s", rr.Code, rr.Body.String(), want)
	}
	if strings.Contains(rr.Body.String(), "TECH") || strings.Contains(rr.Body.String(), "Tallinn") {
		t.Errorf("the reply leaks the technician or the place: %s", rr.Body.String())
	}

	e.appt.list = `[{"id":"old","status":"cancelled"}]`
	if rr := call(e.mux, "GET", apptPath, "", "u@example.com"); strings.TrimSpace(rr.Body.String()) != `{"appointment":null}` {
		t.Errorf("only cancelled: %q", rr.Body.String())
	}
}

func TestAppointmentGet_UpstreamFailures(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	e.appt.listStatus = 500
	if rr := call(e.mux, "GET", apptPath, "", "u@example.com"); rr.Code != 502 {
		t.Errorf("list failure: %d, want 502", rr.Code)
	}
	e.appt.listStatus, e.appt.list = 200, `{"not":"a list"}`
	if rr := call(e.mux, "GET", apptPath, "", "u@example.com"); rr.Code != 502 {
		t.Errorf("unreadable list: %d, want 502", rr.Code)
	}
}

func TestAppointmentBook_BooksForTheCallersCustomerAndTheOrder(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)

	// A client-supplied customer, order or technician must never reach the service.
	body := strings.TrimSuffix(apptBookBody, "}") + `,"customerId":"victim","orderId":"other","relatedParty":[{"id":"TECH-002","role":"technician"}]}`
	rr := call(e.mux, "POST", apptPath, body, "u@example.com")

	if rr.Code != 201 {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	want := `{"appointment":{"id":"appt-1","status":"confirmed","startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `"}}`
	if strings.TrimSpace(rr.Body.String()) != want {
		t.Errorf("body = %s, want %s", rr.Body.String(), want)
	}
	if len(e.appt.requests) != 2 || e.appt.requests[1] != "POST /tmf-api/appointment/v4/appointment" {
		t.Fatalf("upstream = %v", e.appt.requests)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(e.appt.bodies[1]), &sent); err != nil {
		t.Fatal(err)
	}
	wantSent := `{"relatedEntity":[{"id":"` + orderID + `","role":"productOrder"}],"relatedParty":[{"id":"cust-1","role":"customer"}],` +
		`"relatedPlace":{"city":"Tallinn","postcode":"10111"},"validFor":{"endDateTime":"` + apptEnd + `","startDateTime":"` + apptStart + `"}}`
	if e.appt.bodies[1] != wantSent {
		t.Errorf("booking = %s\nwant      %s", e.appt.bodies[1], wantSent)
	}
}

func TestAppointmentBook_WithoutAnAreaSendsNoPlace(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	body := `{"startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `"}`

	if rr := call(e.mux, "POST", apptPath, body, "u@example.com"); rr.Code != 201 {
		t.Fatalf("got %d", rr.Code)
	}
	if strings.Contains(e.appt.bodies[1], "relatedPlace") {
		t.Errorf("booking names a place: %s", e.appt.bodies[1])
	}
}

func TestAppointmentBook_OneAppointmentPerOrder(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	e.appt.list = `[` + createdReply + `]`

	rr := call(e.mux, "POST", apptPath, apptBookBody, "u@example.com")

	if rr.Code != 409 || !strings.Contains(rr.Body.String(), "already has") {
		t.Errorf("got %d %q", rr.Code, rr.Body.String())
	}
	if len(e.appt.requests) != 1 {
		t.Errorf("the booking was sent: %v", e.appt.requests)
	}
	// A cancelled appointment does not count: the order may book again.
	e.appt.list = `[{"id":"old","status":"cancelled"}]`
	if rr := call(e.mux, "POST", apptPath, apptBookBody, "u@example.com"); rr.Code != 201 {
		t.Errorf("after a cancel: %d, want 201", rr.Code)
	}
}

func TestAppointmentBook_ASlotTakenOrNotOfferedIsA409(t *testing.T) {
	for _, status := range []int{409, 400} {
		e := newApptEnv(t, 200, apptOrder)
		e.appt.bookStatus, e.appt.book = status, `{"message":"Tallinn 10111"}`

		rr := call(e.mux, "POST", apptPath, apptBookBody, "u@example.com")

		if rr.Code != 409 || !strings.Contains(rr.Body.String(), "no longer available") || strings.Contains(rr.Body.String(), "10111") {
			t.Errorf("upstream %d: got %d %q", status, rr.Code, rr.Body.String())
		}
	}
}

// The service's own unique index caught a booking that raced past the BFF's check: the customer
// is told the order has an appointment, not that the slot is gone.
func TestAppointmentBook_AnOrderTheServiceSaysIsBookedIsAnAlreadyBooked409(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	e.appt.bookStatus, e.appt.book = 409, `{"code":"orderAlreadyBooked","message":"the order already has an appointment"}`

	rr := call(e.mux, "POST", apptPath, apptBookBody, "u@example.com")

	if rr.Code != 409 || !strings.Contains(rr.Body.String(), "already has an installation appointment") {
		t.Errorf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestAppointmentBook_BadBodies(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	long := strings.Repeat("x", 101)
	for name, body := range map[string]string{
		"empty":         ``,
		"not JSON":      `{`,
		"no times":      `{"city":"Tallinn"}`,
		"bad start":     `{"startDateTime":"tomorrow","endDateTime":"` + apptEnd + `"}`,
		"bad end":       `{"startDateTime":"` + apptStart + `","endDateTime":"later"}`,
		"city too long": `{"startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `","city":"` + long + `"}`,
		"too large":     `{"city":"` + strings.Repeat("a", 2<<20) + `"}`,
	} {
		if rr := call(e.mux, "POST", apptPath, body, "u@example.com"); rr.Code != 400 {
			t.Errorf("%s: %d, want 400", name, rr.Code)
		}
	}
	if len(e.appt.requests) != 0 {
		t.Errorf("a bad body reached the appointment service: %v", e.appt.requests)
	}
}

func TestAppointmentBook_UpstreamFailures(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	e.appt.listStatus = 500
	if rr := call(e.mux, "POST", apptPath, apptBookBody, "u@example.com"); rr.Code != 502 {
		t.Errorf("list failure: %d, want 502", rr.Code)
	}
	e.appt.listStatus = 200
	e.appt.bookStatus = 500
	if rr := call(e.mux, "POST", apptPath, apptBookBody, "u@example.com"); rr.Code != 502 {
		t.Errorf("booking failure: %d, want 502", rr.Code)
	}
	for name, reply := range map[string]string{"not JSON": `<html>`, "no id": `{"status":"confirmed"}`} {
		e.appt.bookStatus, e.appt.book = 201, reply
		if rr := call(e.mux, "POST", apptPath, apptBookBody, "u@example.com"); rr.Code != 502 {
			t.Errorf("%s: %d, want 502", name, rr.Code)
		}
	}
}

func TestAppointment_UnreachableAndBadURLAre502(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	url := e.appt.srv.URL
	e.appt.srv.Close()
	for name, base := range map[string]string{"closed": url, "bad url": "http://bad host"} {
		mux := apptMux(readyCustomer(), e.om.srv.URL, base)
		for _, req := range []struct{ method, path, body string }{{"GET", apptPath, ""}, {"POST", apptPath + "/slots", `{}`}, {"POST", apptPath, apptBookBody}} {
			if rr := call(mux, req.method, req.path, req.body, "u@example.com"); rr.Code != 502 {
				t.Errorf("%s %s %s: %d, want 502", name, req.method, req.path, rr.Code)
			}
		}
	}
}

func TestAppointment_TruncatedBodyIs502(t *testing.T) {
	om := newInventoryStub(t, 200, apptOrder)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	if rr := call(apptMux(readyCustomer(), om.srv.URL, srv.URL), "GET", apptPath, "", "u@example.com"); rr.Code != 502 {
		t.Errorf("truncated body: %d, want 502", rr.Code)
	}
}

func TestAppointment_RoutesAreOffWithoutBothURLs(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	for name, mux := range map[string]*http.ServeMux{
		"no appointment url":      apptMux(readyCustomer(), e.om.srv.URL, ""),
		"no order management url": apptMux(readyCustomer(), "", e.appt.srv.URL),
	} {
		if rr := call(mux, "GET", apptPath, "", "u@example.com"); rr.Code != 404 {
			t.Errorf("%s: %d, want 404", name, rr.Code)
		}
	}
}

func TestHandler_EnableAppointmentRegistersTheRoutes(t *testing.T) {
	e := newApptEnv(t, 200, apptOrder)
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableOrderManagement(e.om.srv.URL)
	h.SetOrderManagementTokenSource(stubTokens{token: "t"})
	h.SetAppointmentTokenSource(stubTokens{token: "t"})
	h.EnableAppointment(e.appt.srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := call(mux, "GET", apptPath, "", "u@example.com"); rr.Code != 200 {
		t.Errorf("status = %d, want 200", rr.Code)
	}
}

// captureLogsWithoutGeneratedFields is captureLogs minus the time and correlation_id attributes. Both
// are generated, never caller data, and their digits (a nanosecond timestamp, a random uuid) can
// contain a probe such as "99999" by chance. Every other byte of every record is kept.
func captureLogsWithoutGeneratedFields(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) != 0 {
				return a
			}
			// Only the generated values go: the record's own time, and a uuid correlation id.
			// A handler logging other data under those keys stays in the output and is searched.
			if a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
				return slog.Attr{}
			}
			if a.Key == "correlation_id" && a.Value.Kind() == slog.KindString {
				if _, err := uuid.Parse(a.Value.String()); err == nil {
					return slog.Attr{}
				}
			}
			return a
		},
	})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// The caller's area is personal data: it reaches the appointment service and nothing else, not the
// logs, on success and on every failure.
func TestAppointment_NeverLogsTheCallersArea(t *testing.T) {
	buf := captureLogsWithoutGeneratedFields(t)
	e := newApptEnv(t, 200, apptOrder)
	area := `"city":"Tallinn-secret-city","postcode":"99999-secret"`
	run := func() {
		call(e.mux, "POST", apptPath+"/slots", `{`+area+`}`, "u@example.com")
		call(e.mux, "POST", apptPath, `{"startDateTime":"`+apptStart+`","endDateTime":"`+apptEnd+`",`+area+`}`, "u@example.com")
		call(e.mux, "POST", apptPath, `{"startDateTime":"bad",`+area+`}`, "u@example.com")
	}
	run()
	e.appt.searchStatus, e.appt.bookStatus, e.appt.listStatus = 500, 500, 500
	e.appt.search, e.appt.book = `{"city":"Tallinn-secret-city"}`, `{"city":"Tallinn-secret-city"}`
	run()
	e.appt.srv.Close()
	run()

	if buf.Len() == 0 {
		t.Fatal("nothing was logged: the test proves nothing")
	}
	for _, secret := range []string{"secret", "99999"} {
		if strings.Contains(buf.String(), secret) {
			t.Errorf("the logs contain the caller's area (%q): %s", secret, buf.String())
		}
	}
}

// newAuthRecordingEnv is an appointment environment that records the Authorization header of each request.
func newAuthRecordingEnv(t *testing.T) (*apptEnv, *[]string) {
	t.Helper()
	e := newApptEnv(t, 200, apptOrder)
	var auths []string
	inner := e.appt.srv.Config.Handler
	e.appt.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		inner.ServeHTTP(w, r)
	})
	return e, &auths
}

func TestAppointment_EveryCallCarriesTheServiceToken(t *testing.T) {
	e, auths := newAuthRecordingEnv(t)
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableOrderManagement(e.om.srv.URL)
	h.SetOrderManagementTokenSource(stubTokens{token: "t"})
	h.EnableAppointment(e.appt.srv.URL)
	h.SetAppointmentTokenSource(stubTokens{token: "appt-token"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	call(mux, "POST", apptPath+"/slots", `{}`, "u@example.com")
	call(mux, "GET", apptPath, "", "u@example.com")
	if rr := call(mux, "POST", apptPath, apptBookBody, "u@example.com"); rr.Code != 201 {
		t.Fatalf("book: %d %s", rr.Code, rr.Body.String())
	}

	// slots (list + search = 2), get (1), book (list + create = 2)
	if len(*auths) != 5 {
		t.Fatalf("upstream calls = %d, want 5", len(*auths))
	}
	for i, a := range *auths {
		if a != "Bearer appt-token" {
			t.Errorf("call %d: Authorization = %q", i, a)
		}
	}
}

func TestAppointment_TokenFailureIsAGeneric502AndNothingIsSent(t *testing.T) {
	e, auths := newAuthRecordingEnv(t)
	orders := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	orders.Enable(e.om.srv.URL)
	h := NewMeAppointmentHandler(orders)
	h.Enable(e.appt.srv.URL)
	h.SetTokenSource(stubTokens{err: errors.New("idp down: client secret rejected")})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	for _, req := range []struct{ method, path, body string }{{"GET", apptPath, ""}, {"POST", apptPath + "/slots", `{}`}, {"POST", apptPath, apptBookBody}} {
		rr := call(mux, req.method, req.path, req.body, "u@example.com")
		if rr.Code != 502 {
			t.Errorf("%s %s: %d, want 502", req.method, req.path, rr.Code)
		}
		if strings.Contains(rr.Body.String(), "idp") || strings.Contains(rr.Body.String(), "secret") {
			t.Errorf("token failure leaked to the browser: %s", rr.Body.String())
		}
	}
	if len(*auths) != 0 {
		t.Errorf("appointment service was called %d times without a token", len(*auths))
	}
}

// With no token source wired the routes are not registered at all: every call is a 404 and nothing
// reaches the service.
func TestAppointment_NoTokenSourceLeavesTheRoutesOff(t *testing.T) {
	e, auths := newAuthRecordingEnv(t)
	orders := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	orders.Enable(e.om.srv.URL)
	orders.SetTokenSource(stubTokens{token: "om-token"})
	h := NewMeAppointmentHandler(orders)
	h.Enable(e.appt.srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	for _, req := range []struct{ method, path, body string }{{"GET", apptPath, ""}, {"POST", apptPath + "/slots", `{}`}, {"POST", apptPath, apptBookBody}} {
		if rr := call(mux, req.method, req.path, req.body, "u@example.com"); rr.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404 (routes off)", req.method, req.path, rr.Code)
		}
	}
	if len(*auths) != 0 {
		t.Errorf("appointment service was called %d times without a token source", len(*auths))
	}
}
