package http

import (
	"strings"
	"testing"
)

const (
	apptCancelPath     = apptPath + "/cancel"
	apptReschedulePath = apptPath + "/reschedule"
	apptNewStart       = "2026-12-29T08:00:00Z"
	apptNewEnd         = "2026-12-29T10:00:00Z"
	apptMoveBody       = `{"startDateTime":"` + apptNewStart + `","endDateTime":"` + apptNewEnd + `"}`
	movedReply         = `{"id":"appt-1","status":"confirmed","validFor":{"startDateTime":"` + apptNewStart + `","endDateTime":"` + apptNewEnd + `"},` +
		`"relatedParty":[{"id":"TECH-001","role":"technician"}],"relatedPlace":{"city":"Tallinn"}}`
	cancelledReply = `{"id":"appt-1","status":"cancelled","validFor":{"startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `"}}`
)

// liveEnv is an environment whose order has a live appointment.
func liveEnv(t *testing.T) *apptEnv {
	t.Helper()
	e := newApptEnv(t, 200, apptOrder)
	e.appt.list = `[{"id":"old","status":"cancelled"},` + createdReply + `]`
	return e
}

func TestAppointmentCancel_CancelsTheLiveAppointmentOfTheCallersOrder(t *testing.T) {
	e := liveEnv(t)
	e.appt.patch = cancelledReply

	rr := call(e.mux, "POST", apptCancelPath, "", "u@example.com")

	want := `{"appointment":{"id":"appt-1","status":"cancelled","startDateTime":"` + apptStart + `","endDateTime":"` + apptEnd + `"}}`
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != want {
		t.Fatalf("got %d %q, want %s", rr.Code, rr.Body.String(), want)
	}
	if len(e.appt.requests) != 2 || e.appt.requests[1] != "PATCH /tmf-api/appointment/v4/appointment/appt-1" {
		t.Fatalf("upstream = %v", e.appt.requests)
	}
	if e.appt.bodies[1] != `{"status":"cancelled"}` {
		t.Errorf("patch = %s", e.appt.bodies[1])
	}
}

func TestAppointmentReschedule_MovesTheLiveAppointmentToTheChosenSlotOnly(t *testing.T) {
	e := liveEnv(t)
	e.appt.patch = movedReply

	// Whatever else the body carries (an appointment id, a technician, a customer) is never forwarded.
	body := strings.TrimSuffix(apptMoveBody, "}") + `,"id":"someone-elses","relatedParty":[{"id":"TECH-002","role":"technician"}],"customerId":"victim"}`
	rr := call(e.mux, "POST", apptReschedulePath, body, "u@example.com")

	want := `{"appointment":{"id":"appt-1","status":"confirmed","startDateTime":"` + apptNewStart + `","endDateTime":"` + apptNewEnd + `"}}`
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != want {
		t.Fatalf("got %d %q, want %s", rr.Code, rr.Body.String(), want)
	}
	if strings.Contains(rr.Body.String(), "TECH") || strings.Contains(rr.Body.String(), "Tallinn") {
		t.Errorf("the reply leaks the technician or the place: %s", rr.Body.String())
	}
	if e.appt.requests[1] != "PATCH /tmf-api/appointment/v4/appointment/appt-1" {
		t.Fatalf("upstream = %v", e.appt.requests)
	}
	if wantSent := `{"validFor":{"endDateTime":"` + apptNewEnd + `","startDateTime":"` + apptNewStart + `"}}`; e.appt.bodies[1] != wantSent {
		t.Errorf("patch = %s, want %s", e.appt.bodies[1], wantSent)
	}
}

func TestAppointmentChange_AnotherCustomersOrderIsA404ThatTouchesNothing(t *testing.T) {
	other := `{"id":"x","state":"completed","relatedParty":[{"id":"cust-2","role":"customer"}]}`
	for name, req := range map[string]struct{ path, body string }{
		"cancel": {apptCancelPath, ""}, "reschedule": {apptReschedulePath, apptMoveBody},
	} {
		e := newApptEnv(t, 200, other)
		rr := call(e.mux, "POST", req.path, req.body, "user@example.com")
		if rr.Code != 404 || !strings.Contains(rr.Body.String(), "Order not found") {
			t.Errorf("%s: got %d %q", name, rr.Code, rr.Body.String())
		}
		if len(e.appt.requests) != 0 {
			t.Errorf("%s: the appointment service was called: %v", name, e.appt.requests)
		}
		if rr := call(e.mux, "POST", req.path, req.body, ""); rr.Code != 401 {
			t.Errorf("%s without a verified email: %d, want 401", name, rr.Code)
		}
	}
}

func TestAppointmentChange_AnOrderWithoutALiveAppointmentIsA404(t *testing.T) {
	for name, req := range map[string]struct{ path, body string }{
		"cancel": {apptCancelPath, ""}, "reschedule": {apptReschedulePath, apptMoveBody},
	} {
		e := newApptEnv(t, 200, apptOrder)
		e.appt.list = `[{"id":"old","status":"cancelled"}]`
		rr := call(e.mux, "POST", req.path, req.body, "u@example.com")
		if rr.Code != 404 || !strings.Contains(rr.Body.String(), "no installation appointment") {
			t.Errorf("%s: got %d %q", name, rr.Code, rr.Body.String())
		}
		if len(e.appt.requests) != 1 {
			t.Errorf("%s: nothing was to be changed, upstream = %v", name, e.appt.requests)
		}
	}
}

func TestAppointmentReschedule_AnOrderWhoseStateTakesNoInstallationIsA409(t *testing.T) {
	order := `{"id":"x","state":"cancelled","relatedParty":[{"id":"cust-1","role":"customer"}]}`
	e := newApptEnv(t, 200, order)
	if rr := call(e.mux, "POST", apptReschedulePath, apptMoveBody, "u@example.com"); rr.Code != 409 || len(e.appt.requests) != 0 {
		t.Errorf("got %d, upstream %v", rr.Code, e.appt.requests)
	}
}

func TestAppointmentReschedule_BadBodies(t *testing.T) {
	e := liveEnv(t)
	for name, body := range map[string]string{
		"empty": ``, "not JSON": `{`, "no times": `{}`,
		"bad start": `{"startDateTime":"tomorrow","endDateTime":"` + apptNewEnd + `"}`,
		"bad end":   `{"startDateTime":"` + apptNewStart + `","endDateTime":"later"}`,
		"too large": `{"city":"` + strings.Repeat("a", 2<<20) + `"}`,
	} {
		if rr := call(e.mux, "POST", apptReschedulePath, body, "u@example.com"); rr.Code != 400 {
			t.Errorf("%s: %d, want 400", name, rr.Code)
		}
	}
	if len(e.appt.requests) != 0 {
		t.Errorf("a bad body reached the appointment service: %v", e.appt.requests)
	}
}

func TestAppointmentChange_RefusedTransitionsAreTheCustomers409(t *testing.T) {
	for _, status := range []int{409, 400} {
		for name, req := range map[string]struct{ path, body, msg string }{
			"cancel":     {apptCancelPath, "", "can no longer be cancelled"},
			"reschedule": {apptReschedulePath, apptMoveBody, "no longer available"},
		} {
			e := liveEnv(t)
			e.appt.patchStatus, e.appt.patch = status, `{"message":"TECH-001 Tallinn 10111"}`
			rr := call(e.mux, "POST", req.path, req.body, "u@example.com")
			if rr.Code != 409 || !strings.Contains(rr.Body.String(), req.msg) || strings.Contains(rr.Body.String(), "TECH") {
				t.Errorf("%s, upstream %d: got %d %q", name, status, rr.Code, rr.Body.String())
			}
		}
	}
}

func TestAppointmentChange_UpstreamFailuresAreAGeneric502(t *testing.T) {
	for name, req := range map[string]struct{ path, body string }{
		"cancel": {apptCancelPath, ""}, "reschedule": {apptReschedulePath, apptMoveBody},
	} {
		e := liveEnv(t)
		e.appt.listStatus = 500
		if rr := call(e.mux, "POST", req.path, req.body, "u@example.com"); rr.Code != 502 {
			t.Errorf("%s list failure: %d, want 502", name, rr.Code)
		}
		e = liveEnv(t)
		e.appt.patchStatus, e.appt.patch = 500, `internal secret`
		if rr := call(e.mux, "POST", req.path, req.body, "u@example.com"); rr.Code != 502 || strings.Contains(rr.Body.String(), "secret") {
			t.Errorf("%s patch failure: %d %q", name, rr.Code, rr.Body.String())
		}
		for reply, label := range map[string]string{`<html>`: "not JSON", `{"status":"cancelled"}`: "no id"} {
			e = liveEnv(t)
			e.appt.patch = reply
			if rr := call(e.mux, "POST", req.path, req.body, "u@example.com"); rr.Code != 502 {
				t.Errorf("%s %s: %d, want 502", name, label, rr.Code)
			}
		}
	}
}
