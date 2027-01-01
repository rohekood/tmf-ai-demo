package handler

import (
	"context"
	"errors"
	"net/http"

	"tmf/services/geo-address/internal/core/domain"
)

// OperatorBase is the path prefix of the operator API.
const OperatorBase = "/operator/v1"

// Operator serves the operator-only API. It is not part of the TMF API and is never mounted on the
// public mux: cmd/server serves it on a listener of its own that binds the loopback interface
// only (GEO_ADDRESS_OPERATOR_PORT, enabled through the chart's env.extra), so it is reachable
// only through kubectl port-forward (the image is distroless: nothing to exec into) and from nowhere
// else.
type Operator struct{ erase Eraser }

// Eraser is the use case of the erasure.
type Eraser interface {
	Run(ctx context.Context, id string) (domain.Erased, error)
}

// NewOperator wires the API to the erasure use case.
func NewOperator(erase Eraser) *Operator { return &Operator{erase: erase} }

// Register mounts the endpoints on mux.
func (o *Operator) Register(mux *http.ServeMux) {
	mux.HandleFunc("DELETE "+OperatorBase+"/geographicAddress/{id}", o.eraseAddress)
}

// eraseAddress answers 204 when it deleted the address (and its stored validations and checks),
// 404 when there was nothing to delete, which is also what the second call of an erasure gets.
func (o *Operator) eraseAddress(w http.ResponseWriter, r *http.Request) {
	_, err := o.erase.Run(r.Context(), r.PathValue("id"))
	if errors.Is(err, domain.ErrUnknownAddress) {
		writeError(w, http.StatusNotFound, "geographic address not found")
		return
	}
	if err != nil {
		internalError(w, "failed to erase address", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
