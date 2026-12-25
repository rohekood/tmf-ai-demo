package handler_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/adapter/handler"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

const (
	validationPath = "/tmf-api/geographicAddressManagement/v4/geographicAddressValidation"
	addressPath    = "/tmf-api/geographicAddressManagement/v4/geographicAddress/"
	checkPath      = "/tmf-api/serviceQualificationManagement/v4/checkServiceQualification"
)

func testCodec() domain.IDCodec {
	c, err := domain.NewIDCodec([]byte("test-secret-0123456789"))
	if err != nil {
		panic(err)
	}
	return c
}

// reg is the register behind server(); tests that fail it or start from scratch replace it.
var reg = newMemRegister()

func service() *usecase.Address {
	codec := testCodec()
	return usecase.New(domain.NewFootprint([]string{"Nowhere"}), reg, &codec)
}

func server() http.Handler {
	mux := http.NewServeMux()
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	handler.NewHTTP(service(), now, func() string { return "res-1" }).Register(mux)
	return mux
}

func do(t *testing.T, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	server().ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return rec, out
}

func TestValidateSuccessThenRetrieve(t *testing.T) {
	rec, out := do(t, http.MethodPost, validationPath,
		`{"submittedGeographicAddress":{"streetName":" Main St ","streetNr":"1","city":"Berlin","postcode":"10115","country":"DE"}}`)
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "success", out["validationResult"])
	assert.Equal(t, "done", out["validationState"])
	assert.Equal(t, "2026-01-02T03:04:05Z", out["validationDate"])
	assert.Equal(t, "GeographicAddressValidation", out["@type"])
	assert.Equal(t, "res-1", out["id"])
	assert.NotContains(t, out, "href", "the validation is not stored, so it has no resource to point at")
	assert.NotContains(t, out, "validationFailures")
	valid := out["validGeographicAddress"].(map[string]any)
	assert.Equal(t, "Main St", valid["streetName"])
	id := valid["id"].(string)
	assert.True(t, domain.IsAddressID(id), "the id is a register id")
	assert.NotContains(t, id+valid["href"].(string), "Main", "the id and the href never carry the street")
	assert.NotContains(t, id+valid["href"].(string), "Berlin")
	assert.Equal(t, "/tmf-api/geographicAddressManagement/v4/geographicAddress/"+id, valid["href"])

	rec, got := do(t, http.MethodGet, addressPath+id, "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, valid, got)
}

func TestValidateFailure(t *testing.T) {
	rec, out := do(t, http.MethodPost, validationPath, `{"submittedGeographicAddress":{"city":"Berlin","postcode":"!"}}`)
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "fail", out["validationResult"])
	assert.NotContains(t, out, "validGeographicAddress")
	assert.Len(t, out["validationFailures"], 2)
}

func TestValidateBadRequests(t *testing.T) {
	for name, body := range map[string]string{"not json": "{", "no address": `{}`} {
		t.Run(name, func(t *testing.T) {
			rec, out := do(t, http.MethodPost, validationPath, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, "400", out["code"])
		})
	}
}

func TestRetrieveUnknown(t *testing.T) {
	rec, out := do(t, http.MethodGet, addressPath+"nope", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "geographic address not found", out["message"])
}

// Address ids are register ids (UUIDs), and the register is the only thing that can resolve one:
// an id it never issued is a 404, a UUID in another spelling included.
func TestRetrieveAnIDTheRegisterNeverIssuedIsA404(t *testing.T) {
	for _, id := range []string{
		"0b9a3f5e-6c1d-4e0a-8f2b-7d4c1a9e5b30", "0B9A3F5E-6C1D-4E0A-8F2B-7D4C1A9E5B30",
		"0b9a3f5e6c1d4e0a8f2b7d4c1a9e5b30", "!!!", "AQ", strings.Repeat("A", domain.MaxIDLen+1),
	} {
		rec, out := do(t, http.MethodGet, addressPath+id, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, id)
		assert.Equal(t, "geographic address not found", out["message"])
	}
}

// An id sealed before the register existed still resolves: the address is registered and the
// resource carries its register id and href, the same on every read.
func TestRetrieveALegacySealedID(t *testing.T) {
	legacy := testCodec().ID(domain.Address{Street: "Main St", City: "Berlin"})
	rec, first := do(t, http.MethodGet, addressPath+legacy, "")
	assert.Equal(t, http.StatusOK, rec.Code)
	id := first["id"].(string)
	assert.True(t, domain.IsAddressID(id))
	assert.NotEqual(t, legacy, id)
	assert.Equal(t, addressPath+id, first["href"])
	assert.Equal(t, "Main St", first["streetName"])

	_, again := do(t, http.MethodGet, addressPath+legacy, "")
	assert.Equal(t, first, again)
	_, byID := do(t, http.MethodGet, addressPath+id, "")
	assert.Equal(t, first, byID)
}

// A readable id (the base64url of the address, which the first version issued) is not accepted,
// and the 404 must not echo what the caller sent.
func TestRetrieveUnknownDoesNotEchoTheAddressID(t *testing.T) {
	id := base64.RawURLEncoding.EncodeToString([]byte("Secret Street|42|Berlin|10115|DE"))
	rec, _ := do(t, http.MethodGet, addressPath+id, "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	body := rec.Body.String()
	for _, leak := range []string{id, "Secret Street", "42", "Berlin", "10115"} {
		assert.NotContains(t, body, leak)
	}
}

// A register that fails is a 500 without detail, on validation and on retrieval (a legacy id
// too, which registers); an invalid address never reaches the register, so it still answers.
func TestARegisterFailureIsA500(t *testing.T) {
	prev := reg
	reg = newMemRegister()
	reg.err = errors.New("connection refused to db.internal")
	t.Cleanup(func() { reg = prev })

	legacy := testCodec().ID(domain.Address{Street: "Main St", City: "Berlin"})
	for name, tc := range map[string]struct{ method, path, body string }{
		"validate":        {http.MethodPost, validationPath, `{"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin"}}`},
		"retrieve":        {http.MethodGet, addressPath + "00000000-0000-4000-8000-000000000001", ""},
		"retrieve legacy": {http.MethodGet, addressPath + legacy, ""},
	} {
		t.Run(name, func(t *testing.T) {
			rec, out := do(t, tc.method, tc.path, tc.body)
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.Equal(t, "internal error", out["message"])
			assert.NotContains(t, rec.Body.String(), "db.internal")
		})
	}
	rec, out := do(t, http.MethodPost, validationPath, `{"submittedGeographicAddress":{"city":"Berlin"}}`)
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "fail", out["validationResult"])
}

func item(city string) string {
	return `{"id":"1","service":{"serviceSpecification":{"id":"CFS_HSI"},"place":[{"role":"installationAddress","@type":"GeographicAddress","streetName":"Main St","city":"` + city + `"}]}}`
}

func TestCheckFeasible(t *testing.T) {
	rec, out := do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+item("Berlin")+`]}`)
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "done", out["state"])
	assert.Equal(t, "CheckServiceQualification", out["@type"])
	assert.NotContains(t, out, "href", "the check is not stored, so it has no resource to point at")
	assert.Equal(t, "2026-01-02T03:04:05Z", out["effectiveQualificationDate"])
	got := out["serviceQualificationItem"].([]any)[0].(map[string]any)
	assert.Equal(t, "qualified", got["qualificationResult"])
	assert.NotContains(t, got, "eligibilityUnavailabilityReason")
	svc := got["service"].(map[string]any)
	assert.Equal(t, map[string]any{"id": "CFS_HSI"}, svc["serviceSpecification"])
	assert.Equal(t, []any{
		map[string]any{"name": "zoneId", "value": "ZONE_A"},
		map[string]any{"name": "technology", "value": "GPON"},
	}, svc["serviceCharacteristic"])
	assert.Equal(t, "installationAddress", svc["place"].([]any)[0].(map[string]any)["role"])
}

func TestCheckUnqualified(t *testing.T) {
	_, out := do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+item("Nowhere")+`,{"id":"2","service":{"place":[{"city":"Berlin"}]}}]}`)
	items := out["serviceQualificationItem"].([]any)

	first := items[0].(map[string]any)
	assert.Equal(t, "unqualified", first["qualificationResult"])
	assert.Equal(t, []any{map[string]any{"code": "OUT_OF_FOOTPRINT", "label": "the address is outside the network footprint"}},
		first["eligibilityUnavailabilityReason"])

	second := items[1].(map[string]any)
	assert.Equal(t, "unqualified", second["qualificationResult"])
	reason := second["eligibilityUnavailabilityReason"].([]any)[0].(map[string]any)
	assert.Equal(t, "INVALID_ADDRESS", reason["code"])
	assert.Equal(t, "the address is invalid; street is required", reason["label"])
}

func TestCheckBadRequests(t *testing.T) {
	many := strings.Repeat(item("Berlin")+",", 20) + item("Berlin")
	for name, body := range map[string]string{
		"not json": "{",
		"no items": `{}`,
		"no place": `{"serviceQualificationItem":[{"id":"1","service":{}}]}`,
		"too many": `{"serviceQualificationItem":[` + many + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec, _ := do(t, http.MethodPost, checkPath, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

// brokenWriter fails every body write, as a client that hung up would.
type brokenWriter struct{ httptest.ResponseRecorder }

func (*brokenWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }

func TestAnAnswerThatCannotBeWrittenIsLoggedNotFatal(t *testing.T) {
	w := &brokenWriter{*httptest.NewRecorder()}
	server().ServeHTTP(w, httptest.NewRequest(http.MethodGet, addressPath+"nope", nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
}
