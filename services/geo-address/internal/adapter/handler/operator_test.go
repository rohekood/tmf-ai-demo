package handler_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/geo-address/internal/adapter/handler"
	"tmf/services/geo-address/internal/core/domain"
)

type stubErase struct {
	err error
	id  string
}

func (s *stubErase) Run(_ context.Context, id string) (domain.Erased, error) {
	s.id = id
	return domain.Erased{Addresses: 1}, s.err
}

func erase(t *testing.T, err error) (int, *stubErase) {
	t.Helper()
	st := &stubErase{err: err}
	mux := http.NewServeMux()
	handler.NewOperator(st).Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, handler.OperatorBase+"/geographicAddress/abc", nil))
	return rec.Code, st
}

func TestOperatorEraseAnswers204404And500(t *testing.T) {
	code, st := erase(t, nil)
	assert.Equal(t, http.StatusNoContent, code)
	assert.Equal(t, "abc", st.id)
	code, _ = erase(t, domain.ErrUnknownAddress)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = erase(t, errors.New("db down"))
	assert.Equal(t, http.StatusInternalServerError, code)
}

func TestOperatorAPIIsNotOnThePublicMux(t *testing.T) {
	mux := http.NewServeMux()
	handler.NewHTTP(nil, nil).Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, handler.OperatorBase+"/geographicAddress/abc", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, addressPath+"abc", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "the public address resource cannot be deleted")
}
