package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/health"
	"tmf/pkg/porttest"
	"tmf/services/geo-address/internal/adapter/handler"
)

func TestReadOperatorPort(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	p, err := readOperatorPort(env(nil))
	require.NoError(t, err)
	assert.Empty(t, p, "off by default")
	p, err = readOperatorPort(env(map[string]string{"GEO_ADDRESS_OPERATOR_PORT": " 9090 "}))
	require.NoError(t, err)
	assert.Equal(t, "9090", p)
	for _, bad := range []string{"0", "x", "70000"} {
		_, err = readOperatorPort(env(map[string]string{"GEO_ADDRESS_OPERATOR_PORT": bad}))
		assert.ErrorContains(t, err, "GEO_ADDRESS_OPERATOR_PORT", bad)
	}
	_, err = readOperatorPort(env(map[string]string{"GEO_ADDRESS_OPERATOR_PORT": "8081", "HTTP_PORT": "8081"}))
	assert.ErrorContains(t, err, "must differ")
}

func TestRun_RejectsAnInvalidOperatorPort(t *testing.T) {
	err := run(t.Context(), testEnv(map[string]string{"GEO_ADDRESS_OPERATOR_PORT": "nope"}))
	assert.ErrorContains(t, err, "GEO_ADDRESS_OPERATOR_PORT")
}

// opSentinel is the operator port tests ask for; operatorBound binds port 0 instead.
const opSentinel = "65533"

// operatorBound makes the operator listener bind loopback port 0 and report the port.
func operatorBound(t *testing.T, fail bool) func() string {
	t.Helper()
	bound := porttest.NewBound()
	old := listenOperator
	listenOperator = func(addr string, h http.Handler) (*health.Server, error) {
		if fail {
			return nil, assert.AnError
		}
		assert.Equal(t, "127.0.0.1:"+opSentinel, addr, "the operator API binds the loopback interface only")
		srv, err := old("127.0.0.1:0", h)
		if err == nil {
			bound.Record(srv.Addr())
		}
		return srv, err
	}
	t.Cleanup(func() { listenOperator = old })
	return func() string { t.Helper(); return bound.Wait(t, "operator server") }
}

func TestRun_OperatorFailsWhenItsPortCannotBeBound(t *testing.T) {
	operatorBound(t, true)
	err := run(t.Context(), testEnv(map[string]string{"GEO_ADDRESS_OPERATOR_PORT": opSentinel, "DB_URL": newDatabase(t, "operator_bind")}))
	assert.ErrorContains(t, err, "failed to start operator http server")
}

func del(t *testing.T, url string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// The whole path: validate and check through the public API, erase through the operator API, and
// the address, its validation and its check answer 404 while another address is untouched.
func TestRun_OperatorErasesAnAddressAndWhatStoresIt(t *testing.T) {
	opPort := operatorBound(t, false)
	base, stop := startService(t, map[string]string{
		"DB_URL": newDatabase(t, "operator_erase"), "GEO_GAZETTEER_STRICT": "false", "GEO_ADDRESS_OPERATOR_PORT": opSentinel,
	})
	defer stop()
	op := "http://127.0.0.1:" + opPort() + handler.OperatorBase

	validate := func(street string) map[string]any {
		return post(t, base+"/tmf-api/geographicAddressManagement/v4/geographicAddressValidation",
			`{"submittedGeographicAddress":{"streetName":"`+street+`","city":"Berlin"}}`)
	}
	gone, kept := validate("Goneweg"), validate("Keptweg")
	goneAddr := gone["validGeographicAddress"].(map[string]any)
	keptAddr := kept["validGeographicAddress"].(map[string]any)
	check := post(t, base+"/tmf-api/serviceQualificationManagement/v4/checkServiceQualification",
		`{"serviceQualificationItem":[{"id":"1","service":{"place":[{"streetName":"Goneweg","city":"Berlin"}]}}]}`)

	assert.Equal(t, http.StatusNoContent, del(t, op+"/geographicAddress/"+goneAddr["id"].(string)))
	assert.Equal(t, http.StatusNotFound, del(t, op+"/geographicAddress/"+goneAddr["id"].(string)), "a second erasure finds nothing")
	for _, href := range []string{goneAddr["href"].(string), gone["href"].(string), check["href"].(string)} {
		code, _ := get(t, base+href)
		assert.Equal(t, http.StatusNotFound, code, href)
	}
	for _, href := range []string{keptAddr["href"].(string), kept["href"].(string)} {
		code, _ := get(t, base+href)
		assert.Equal(t, http.StatusOK, code, href)
	}
	// Not on the public port.
	assert.Equal(t, http.StatusNotFound, del(t, base+handler.OperatorBase+"/geographicAddress/"+keptAddr["id"].(string)))
}
