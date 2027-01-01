package httpserver

import (
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListenServesAndCloses(t *testing.T) {
	s, err := Listen("127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	require.NoError(t, err)

	resp, err := http.Get("http://" + s.Addr() + "/")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, "ok", string(body))

	s.Close()
	_, err = http.Get("http://" + s.Addr() + "/")
	assert.Error(t, err, "closed")
}

func TestListenFailsWhenTheAddressIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	_, err = Listen(ln.Addr().String(), http.NotFoundHandler())

	assert.Error(t, err)
}

func TestServeLogsAnUnexpectedFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &Server{srv: &http.Server{}, ln: ln}
	require.NoError(t, ln.Close()) // Accept fails with something other than ErrServerClosed

	assert.NotPanics(t, s.serve)
}
