package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tmf/pkg/rabbitmq"
)

type syncCall struct{ user, customer string }

type recordingSync struct{ calls []syncCall }

func (r *recordingSync) CustomerProvisioned(user, customer string) {
	r.calls = append(r.calls, syncCall{user, customer})
}

func provisionAs(t *testing.T, h *MeHandler, sub string) *httptest.ResponseRecorder {
	t.Helper()
	req := withEmail(httptest.NewRequest("POST", "/", strings.NewReader(`{"givenName":"A","familyName":"B"}`)), "u@example.com")
	if sub != "" {
		req = req.WithContext(context.WithValue(req.Context(), rabbitmq.ContextKeyUser, sub))
	}
	w := httptest.NewRecorder()
	h.Provision(w, req)
	return w
}

func TestProvision_WritesCustomerIDToIdentityProvider(t *testing.T) {
	existing := &scriptedRPC{replies: map[string][]byte{
		queryPartySearch:    []byte(`[{"id":"p1"}]`),
		queryCustomerSearch: []byte(`[{"id":"c1"}]`),
	}}
	created := &scriptedRPC{replies: map[string][]byte{
		queryPartySearch:    []byte(`[{"id":"p1"}]`),
		queryCustomerSearch: []byte(`[]`),
		cmdCustomerOnboard:  []byte(`{"id":"c2"}`),
	}}

	for name, tc := range map[string]struct {
		rpc  *scriptedRPC
		want syncCall
	}{
		"customer already resolved": {existing, syncCall{"auth0|u1", "c1"}},
		"customer just created":     {created, syncCall{"auth0|u1", "c2"}},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recordingSync{}
			h := NewMeHandler(tc.rpc.client())
			h.SetIdentitySync(rec)
			if w := provisionAs(t, h, "auth0|u1"); w.Code != http.StatusCreated {
				t.Fatalf("status = %d body = %q", w.Code, w.Body.String())
			}
			if len(rec.calls) != 1 || rec.calls[0] != tc.want {
				t.Errorf("calls = %+v, want [%+v]", rec.calls, tc.want)
			}
		})
	}

	t.Run("no sync configured: provisioning unchanged", func(t *testing.T) {
		h := NewMeHandler(existing.client())
		if w := provisionAs(t, h, "auth0|u1"); w.Code != http.StatusCreated {
			t.Errorf("status = %d", w.Code)
		}
	})
	t.Run("no token subject: skipped, provision still succeeds", func(t *testing.T) {
		rec := &recordingSync{}
		h := NewMeHandler(existing.client())
		h.SetIdentitySync(rec)
		if w := provisionAs(t, h, ""); w.Code != http.StatusCreated || len(rec.calls) != 0 {
			t.Errorf("status = %d calls = %+v", w.Code, rec.calls)
		}
	})
	t.Run("customer reply without an id: skipped", func(t *testing.T) {
		rpc := &scriptedRPC{replies: map[string][]byte{
			queryPartySearch:    []byte(`[{"id":"p1"}]`),
			queryCustomerSearch: []byte(`[{"name":"x"}]`),
		}}
		rec := &recordingSync{}
		h := NewMeHandler(rpc.client())
		h.SetIdentitySync(rec)
		if w := provisionAs(t, h, "auth0|u1"); w.Code != http.StatusCreated || len(rec.calls) != 0 {
			t.Errorf("status = %d calls = %+v", w.Code, rec.calls)
		}
	})
	t.Run("a failed provision writes nothing", func(t *testing.T) {
		rec := &recordingSync{}
		h := NewMeHandler((&scriptedRPC{errs: map[string]error{queryPartySearch: context.Canceled}}).client())
		h.SetIdentitySync(rec)
		if w := provisionAs(t, h, "auth0|u1"); w.Code == http.StatusCreated || len(rec.calls) != 0 {
			t.Errorf("status = %d calls = %+v", w.Code, rec.calls)
		}
	})
	t.Run("Handler forwards the setter to the me handler", func(t *testing.T) {
		rec := &recordingSync{}
		h := NewHandler(existing.client(), nil)
		h.SetIdentitySync(rec)
		if w := provisionAs(t, h.meHandler, "auth0|u1"); w.Code != http.StatusCreated || len(rec.calls) != 1 {
			t.Errorf("status = %d calls = %+v", w.Code, rec.calls)
		}
	})
}
