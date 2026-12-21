package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestGetQualificationSession_ErrorEnvelope: the qualification service answers an
// unknown or expired session with {"error","code":"NOT_FOUND"}; the BFF maps it to 404.
func TestGetQualificationSession_ErrorEnvelope(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  int
	}{
		{"not found", `{"error":"session not found","code":"NOT_FOUND"}`, http.StatusNotFound},
		{"expired", `{"error":"session expired","code":"NOT_FOUND"}`, http.StatusNotFound},
		{"internal", `{"error":"internal error","code":"INTERNAL"}`, http.StatusBadGateway},
		{"no code", `{"error":"saga not found"}`, http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := &MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
				return []byte(c.reply), nil
			}}
			mux := http.NewServeMux()
			NewOrderHandler(client).RegisterRoutes(mux)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/qualification/session/s1", nil))
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d (body %s)", w.Code, c.want, w.Body)
			}
			var body struct{ Error, CorrelationID string }
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error == "" || body.CorrelationID == "" {
				t.Errorf("body = %s err %v", w.Body, err)
			}
		})
	}
}
