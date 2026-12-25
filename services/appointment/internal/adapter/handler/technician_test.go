package handler_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

const techPath = "/tmf-api/workOrderManagement/v4/technician"

func sampleTech() *domain.Technician {
	return &domain.Technician{
		ID: "TECH-009", Name: "Ann",
		Shifts: []domain.Shift{{Weekday: time.Monday, Start: 480, End: 960}, {Weekday: time.Sunday, Start: 0, End: 1440}},
		Areas:  []string{"utrecht"},
	}
}

const techJSON = `{"id":"TECH-009","name":"Ann","shift":[{"dayOfWeek":"Monday","startTime":"08:00","endTime":"16:00"},
  {"dayOfWeek":"sunday","startTime":"00:00","endTime":"24:00"}],"coverageArea":["Utrecht"],"ignored":1}`

func TestSearchAndBook_PassTheCityAndPostcodeAsThePlace(t *testing.T) {
	svc := &fakeService{appt: sampleAppt(), wo: sampleWO()}
	rec := serve(t, svc, http.MethodPost, searchPath, `{"relatedPlace":{"id":"p","city":"Utrecht","postcode":"3511 AB"}}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, domain.Place{City: "Utrecht", Postcode: "3511 AB"}, svc.gotSearch.Place)
	assert.Equal(t, map[string]any{"id": "p", "city": "Utrecht", "postcode": "3511 AB"}, decode(t, rec)["relatedPlace"])

	rec = serve(t, svc, http.MethodPost, searchPath, `{"requestedTimeSlot":[{"validFor":{"startDateTime":"2026-12-29T08:00:00Z"}}],"relatedPlace":{"city":"Delft"}}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, domain.Place{City: "Delft"}, svc.gotSearch.Place)

	rec = serve(t, svc, http.MethodPost, searchPath, `{}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.True(t, svc.gotSearch.Place.IsZero())

	serve(t, svc, http.MethodPost, apptPath,
		`{"validFor":{"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z"},"relatedPlace":{"id":"p","postcode":"3511AB"}}`)
	assert.Equal(t, domain.Place{Postcode: "3511AB"}, svc.gotBooking.Place)
	assert.Equal(t, "p", svc.gotBooking.PlaceID)
}

func TestAppointmentShowsThePlaceItWasBookedFor(t *testing.T) {
	a := sampleAppt()
	a.PlaceID, a.Place = "", domain.Place{City: "Utrecht"}
	rec := serve(t, &fakeService{appt: a}, http.MethodGet, apptPath+"/"+a.ID, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"city": "Utrecht"}, decode(t, rec)["relatedPlace"])
}

func TestTechnicians_ListAndGet(t *testing.T) {
	svc := &fakeService{techs: []domain.Technician{*sampleTech(), {ID: "TECH-010", Name: "Bob"}}, tech: sampleTech()}

	rec := serve(t, svc, http.MethodGet, techPath, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "2", rec.Header().Get("X-Total-Count"))
	assert.JSONEq(t, `[{"id":"TECH-009","href":"`+techPath+`/TECH-009","name":"Ann","@type":"Technician",
	  "shift":[{"dayOfWeek":"monday","startTime":"08:00","endTime":"16:00"},{"dayOfWeek":"sunday","startTime":"00:00","endTime":"24:00"}],
	  "coverageArea":["utrecht"]},
	 {"id":"TECH-010","href":"`+techPath+`/TECH-010","name":"Bob","@type":"Technician","shift":[],"coverageArea":[]}]`, rec.Body.String())

	rec = serve(t, svc, http.MethodGet, techPath+"/TECH-009", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "TECH-009", svc.gotID)
	assert.Equal(t, "Ann", decode(t, rec)["name"])

	assertError(t, serve(t, svc, http.MethodGet, techPath+"/-bad", ""), 404, "notFound")
	assertError(t, serve(t, &fakeService{err: domain.ErrNotFound}, http.MethodGet, techPath+"/TECH-404", ""), 404, "notFound")
	assertError(t, serve(t, &fakeService{err: errors.New("boom")}, http.MethodGet, techPath, ""), 500, "internalError")
}

func TestTechnicians_Create(t *testing.T) {
	svc := &fakeService{tech: sampleTech()}
	rec := serve(t, svc, http.MethodPost, techPath, techJSON)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, techPath+"/TECH-009", rec.Header().Get("Location"))
	assert.Equal(t, domain.Technician{
		ID: "TECH-009", Name: "Ann", Areas: []string{"Utrecht"},
		Shifts: []domain.Shift{{Weekday: time.Monday, Start: 480, End: 960}, {Weekday: time.Sunday, Start: 0, End: 1440}},
	}, svc.gotTech)

	assertError(t, serve(t, svc, http.MethodPost, techPath, `[`), 400, "badRequest")
	assertError(t, serve(t, &fakeService{err: domain.ErrAlreadyExists}, http.MethodPost, techPath, techJSON), 409, "conflict")
	assertError(t, serve(t, &fakeService{err: domain.Invalid("no")}, http.MethodPost, techPath, techJSON), 400, "invalidBody")
	for _, body := range map[string]string{
		"day":   `{"id":"T","name":"n","shift":[{"dayOfWeek":"funday","startTime":"08:00","endTime":"09:00"}]}`,
		"start": `{"id":"T","name":"n","shift":[{"dayOfWeek":"monday","startTime":"8","endTime":"09:00"}]}`,
		"end":   `{"id":"T","name":"n","shift":[{"dayOfWeek":"monday","startTime":"08:00","endTime":"nine"}]}`,
	} {
		assertError(t, serve(t, svc, http.MethodPost, techPath, body), 400, "invalidBody")
	}
}

func TestTechnicians_Put(t *testing.T) {
	svc := &fakeService{tech: sampleTech()}
	rec := serve(t, svc, http.MethodPut, techPath+"/TECH-009", techJSON)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "TECH-009", svc.gotTech.ID)

	// The id may be left out of the body: the path names it.
	rec = serve(t, svc, http.MethodPut, techPath+"/TECH-009", `{"name":"Ann"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "TECH-009", svc.gotTech.ID)

	assertError(t, serve(t, svc, http.MethodPut, techPath+"/TECH-010", techJSON), 400, "invalidBody")
	assertError(t, serve(t, svc, http.MethodPut, techPath+"/-bad", techJSON), 404, "notFound")
	assertError(t, serve(t, svc, http.MethodPut, techPath+"/TECH-009", `[`), 400, "badRequest")
	assertError(t, serve(t, svc, http.MethodPut, techPath+"/TECH-009",
		`{"shift":[{"dayOfWeek":"x"}]}`), 400, "invalidBody")
	assertError(t, serve(t, &fakeService{err: domain.ErrNotFound}, http.MethodPut, techPath+"/TECH-009", techJSON), 404, "notFound")
}

var _ ports.Scheduling = (*fakeService)(nil)
