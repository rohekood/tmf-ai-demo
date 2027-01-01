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

	"tmf/services/geo-address/internal/adapter/gis"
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

// recs is the store of the validations and checks behind server(); tests that fail it replace it.
var recs = newMemRecords()

// specs is the specification table behind server(): CFS_GPON needs GPON or XGS, CFS_DSL VDSL.
var specs = domain.SpecTechnologies{"CFS_GPON": {"GPON", "XGS"}, "CFS_DSL": {"VDSL"}}

func service() *usecase.Address {
	codec := testCodec()
	return usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), nil, false), reg, recs, &codec, usecase.WithSpecTechnologies(specs))
}

func server() http.Handler {
	mux := http.NewServeMux()
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	handler.NewHTTP(service(), now).Register(mux)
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
	vid := out["id"].(string)
	assert.True(t, domain.IsResourceID(vid))
	assert.Equal(t, validationPath+"/"+vid, out["href"])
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

	rec, again := do(t, http.MethodGet, out["href"].(string), "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, out, again, "the href serves the validation that was answered")
}

func TestValidateFailure(t *testing.T) {
	rec, out := do(t, http.MethodPost, validationPath, `{"submittedGeographicAddress":{"city":"Berlin","postcode":"!"}}`)
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "fail", out["validationResult"])
	assert.NotContains(t, out, "validGeographicAddress")
	assert.Len(t, out["validationFailures"], 2)

	rec, got := do(t, http.MethodGet, out["href"].(string), "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, out, got)
}

func TestRetrieveValidationUnknownOrMalformedIs404(t *testing.T) {
	for _, id := range []string{"nope", "11111111-0000-4000-8000-999999999999", strings.ToUpper("11111111-0000-4000-8000-00000000000a"), "res-1"} {
		rec, out := do(t, http.MethodGet, validationPath+"/"+id, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, id)
		assert.Equal(t, "geographic address validation not found", out["message"])
		assert.NotContains(t, rec.Body.String(), id)
	}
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
	cid := out["id"].(string)
	assert.True(t, domain.IsResourceID(cid))
	assert.Equal(t, checkPath+"/"+cid, out["href"])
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

// A store that fails is a 500 without detail on every path that uses it.
func TestAStoreFailureIsA500(t *testing.T) {
	prev := recs
	recs = newMemRecords()
	t.Cleanup(func() { recs = prev })
	_, saved := do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+item("Berlin")+`]}`)
	_, savedV := do(t, http.MethodPost, validationPath, `{"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin"}}`)
	recs.err = errors.New("connection refused to db.internal")

	for name, tc := range map[string]struct{ method, path, body string }{
		"save validation":     {http.MethodPost, validationPath, `{"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin"}}`},
		"save invalid":        {http.MethodPost, validationPath, `{"submittedGeographicAddress":{"city":"Berlin"}}`},
		"get validation":      {http.MethodGet, savedV["href"].(string), ""},
		"save check":          {http.MethodPost, checkPath, `{"serviceQualificationItem":[` + item("Berlin") + `]}`},
		"get check":           {http.MethodGet, saved["href"].(string), ""},
		"list checks":         {http.MethodGet, checkPath, ""},
		"list checks, filter": {http.MethodGet, checkPath + "?limit=3", ""},
	} {
		t.Run(name, func(t *testing.T) {
			rec, out := do(t, tc.method, tc.path, tc.body)
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.Equal(t, "internal error", out["message"])
			assert.NotContains(t, rec.Body.String(), "db.internal")
		})
	}
}

func TestRetrieveCheck(t *testing.T) {
	_, created := do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+item("Berlin")+`,`+item("Nowhere")+`]}`)
	rec, got := do(t, http.MethodGet, created["href"].(string), "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, created, got, "the href serves the check that was answered, items in order")
	items := got["serviceQualificationItem"].([]any)
	assert.Equal(t, "qualified", items[0].(map[string]any)["qualificationResult"])
	assert.Equal(t, "unqualified", items[1].(map[string]any)["qualificationResult"])
}

func TestRetrieveCheckUnknownOrMalformedIs404(t *testing.T) {
	_, v := do(t, http.MethodPost, validationPath, `{"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin"}}`)
	for _, id := range []string{"nope", "11111111-0000-4000-8000-999999999999", v["id"].(string), strings.Repeat("a", 3000)} {
		rec, out := do(t, http.MethodGet, checkPath+"/"+id, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, id)
		assert.Equal(t, "check service qualification not found", out["message"])
	}
}

func specItem(id, spec, city string) string {
	return `{"id":"` + id + `","service":{"serviceSpecification":{"id":"` + spec + `"},"place":[{"streetName":"Main St","city":"` + city + `"}]}}`
}

// The same address is qualified for one specification and refused for another: the technology of
// the address (GPON here) must be one the specification lists. A specification the table does not
// list, or none, has no requirement.
func TestCheckFeasibilityDependsOnTheServiceSpecification(t *testing.T) {
	_, out := do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+
		specItem("a", "CFS_GPON", "Berlin")+","+specItem("b", "CFS_DSL", "Berlin")+","+specItem("c", "CFS_OTHER", "Berlin")+
		`,{"id":"d","service":{"place":[{"streetName":"Main St","city":"Berlin"}]}}]}`)
	items := out["serviceQualificationItem"].([]any)
	results := []string{}
	for _, it := range items {
		results = append(results, it.(map[string]any)["qualificationResult"].(string))
	}
	assert.Equal(t, []string{"qualified", "unqualified", "qualified", "qualified"}, results)

	refused := items[1].(map[string]any)
	assert.Equal(t, []any{map[string]any{"code": "TECHNOLOGY_UNAVAILABLE",
		"label": "the technology offered at the address cannot deliver the service specification"}}, refused["eligibilityUnavailabilityReason"])
	assert.NotContains(t, refused["service"].(map[string]any), "serviceCharacteristic")
	assert.Equal(t, map[string]any{"id": "CFS_DSL"}, refused["service"].(map[string]any)["serviceSpecification"])
	assert.NotContains(t, items[3].(map[string]any)["service"], "serviceSpecification")
}

func TestCheckTooLongFieldsAreRejected(t *testing.T) {
	long := strings.Repeat("ü", 201)
	for name, body := range map[string]string{
		"spec": `{"serviceQualificationItem":[` + specItem("1", long, "Berlin") + `]}`,
		"id":   `{"serviceQualificationItem":[` + specItem(long, "S", "Berlin") + `]}`,
		"role": `{"serviceQualificationItem":[{"id":"1","service":{"place":[{"role":"` + long + `","city":"Berlin"}]}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec, _ := do(t, http.MethodPost, checkPath, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
	rec, _ := do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+specItem(strings.Repeat("ü", 200), strings.Repeat("ü", 200), "Berlin")+`]}`)
	assert.Equal(t, http.StatusCreated, rec.Code, "200 characters are fine")
}

func list(t *testing.T, query string) (*httptest.ResponseRecorder, []map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	server().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, checkPath+query, nil))
	var out []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestListChecksFiltersAndPages(t *testing.T) {
	prev := recs
	recs = newMemRecords()
	t.Cleanup(func() { recs = prev })
	for _, spec := range []string{"CFS_GPON", "CFS_DSL", "CFS_GPON"} {
		rec, _ := do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+specItem("1", spec, "Berlin")+`]}`)
		require.Equal(t, http.StatusCreated, rec.Code)
	}

	rec, all := list(t, "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Len(t, all, 3)
	assert.Equal(t, "3", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "3", rec.Header().Get("X-Result-Count"))
	assert.Equal(t, domain.CheckFilter{Limit: 20}, recs.lastFilter, "the default page")
	assert.Contains(t, all[0], "href")

	rec, bySpec := list(t, "?serviceSpecification.id=CFS_GPON&limit=1&offset=1&qualificationResult=qualified")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Len(t, bySpec, 1)
	assert.Equal(t, "2", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "1", rec.Header().Get("X-Result-Count"))
	assert.Equal(t, domain.CheckFilter{SpecificationID: "CFS_GPON", Result: "qualified", Limit: 1, Offset: 1}, recs.lastFilter)

	rec, none := list(t, "?serviceSpecification.id=NOPE")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "[]\n", rec.Body.String(), "an empty page is an empty array")
	assert.Empty(t, none)
}

func TestListChecksValidatesTheQuery(t *testing.T) {
	for _, q := range []string{
		"?limit=0", "?limit=101", "?limit=x", "?limit=", "?limit=1&limit=2",
		"?offset=-1", "?offset=10001", "?offset=x",
		"?serviceSpecification.id=", "?serviceSpecification.id=" + strings.Repeat("a", 201),
		"?qualificationResult=maybe", "?qualificationResult=",
		"?unknown=1", "?state=done",
	} {
		rec, _ := list(t, q)
		assert.Equal(t, http.StatusBadRequest, rec.Code, q)
	}
	for _, q := range []string{"?limit=100", "?limit=1", "?offset=0", "?offset=10000", "?qualificationResult=unqualified"} {
		rec, _ := list(t, q)
		assert.Equal(t, http.StatusOK, rec.Code, q)
	}
}

// A control character (NUL above all: Postgres refuses it in text, SQLSTATE 22021) in any text the
// client submits is a 400 in the TMF error shape, before anything is looked up or stored, and the
// message names the field and never the value.
func TestValidationRejectsControlCharactersInEveryAddressField(t *testing.T) {
	for _, bad := range []string{`\u0000`, `\u0007`, `\n`, `\t`, `\u007f`, `\u0085`} {
		for _, f := range []string{"streetName", "streetNr", "city", "postcode", "country"} {
			t.Run(f+" "+bad, func(t *testing.T) {
				prev := recs
				recs = newMemRecords()
				t.Cleanup(func() { recs = prev })
				addr := map[string]string{"streetName": "Main St", "streetNr": "1", "city": "Berlin", "postcode": "10115", "country": "DE"}
				body := `{"submittedGeographicAddress":{`
				for k, v := range addr {
					if k == f {
						v = "x" + bad + "y"
					}
					body += `"` + k + `":"` + v + `",`
				}
				rec, out := do(t, http.MethodPost, validationPath, strings.TrimSuffix(body, ",")+`}}`)
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Equal(t, "400", out["code"])
				assert.Equal(t, "Bad Request", out["reason"])
				assert.Equal(t, "submittedGeographicAddress."+f+" must not contain control characters", out["message"])
				assert.Empty(t, recs.validations, "nothing is stored")
			})
		}
	}
}

func TestCheckRejectsControlCharactersInEveryTextField(t *testing.T) {
	item := func(field string) string {
		v := map[string]string{"id": "1", "spec": "S", "role": "install", "streetName": "Main St", "streetNr": "1", "city": "Berlin", "postcode": "10115", "country": "DE"}
		v[field] = "a\\u0000b"
		return `{"serviceQualificationItem":[` + specItemFull(v) + `]}`
	}
	for field, name := range map[string]string{
		"id":         "serviceQualificationItem[0].id",
		"spec":       "serviceQualificationItem[0].service.serviceSpecification.id",
		"role":       "serviceQualificationItem[0].service.place[0].role",
		"streetName": "serviceQualificationItem[0].service.place[0].streetName",
		"streetNr":   "serviceQualificationItem[0].service.place[0].streetNr",
		"city":       "serviceQualificationItem[0].service.place[0].city",
		"postcode":   "serviceQualificationItem[0].service.place[0].postcode",
		"country":    "serviceQualificationItem[0].service.place[0].country",
	} {
		t.Run(field, func(t *testing.T) {
			prev := recs
			recs = newMemRecords()
			t.Cleanup(func() { recs = prev })
			rec, out := do(t, http.MethodPost, checkPath, item(field))
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, "400", out["code"])
			assert.Equal(t, name+" must not contain control characters", out["message"])
			assert.Empty(t, recs.checks, "nothing is stored")
		})
	}
	t.Run("a later item is named by its index", func(t *testing.T) {
		rec, out := do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+specItem("1", "S", "Berlin")+`,`+specItem("2", "S", "Ber\\u0000lin")+`]}`)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, out["message"], "serviceQualificationItem[1].service.place[0].city")
	})
}

func specItemFull(v map[string]string) string {
	return `{"id":"` + v["id"] + `","service":{"serviceSpecification":{"id":"` + v["spec"] + `"},"place":[{"role":"` + v["role"] +
		`","streetName":"` + v["streetName"] + `","streetNr":"` + v["streetNr"] + `","city":"` + v["city"] +
		`","postcode":"` + v["postcode"] + `","country":"` + v["country"] + `"}]}}`
}

func TestListRejectsAControlCharacterInTheSpecificationFilter(t *testing.T) {
	rec, _ := list(t, "?serviceSpecification.id=CFS%00X")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "serviceSpecification.id must not contain control characters")
}

// Ordinary text with spaces, accents and punctuation is not a control character.
func TestCheckAndValidationAcceptOrdinaryText(t *testing.T) {
	rec, _ := do(t, http.MethodPost, validationPath, `{"submittedGeographicAddress":{"streetName":"Große Straße 1-3, Hof","city":"Köln"}}`)
	assert.Equal(t, http.StatusCreated, rec.Code)
	rec, _ = do(t, http.MethodPost, checkPath, `{"serviceQualificationItem":[`+specItem("1", "S", "Köln")+`]}`)
	assert.Equal(t, http.StatusCreated, rec.Code)
}
