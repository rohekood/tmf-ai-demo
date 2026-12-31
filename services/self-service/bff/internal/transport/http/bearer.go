package http

import (
	"context"
	"errors"
	"net/http"
)

// errNoTokenSource is returned instead of calling a backend API when no service credential is
// wired: the BFF fails closed rather than sending an unauthenticated request.
var errNoTokenSource = errors.New("no service token source configured")

// setBearer presents the service token from ts on req. A nil ts is an error (fail closed): the
// caller must not send the request.
func setBearer(ctx context.Context, req *http.Request, ts TokenSource) error {
	if ts == nil {
		return errNoTokenSource
	}
	token, err := ts.Token(ctx)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}
