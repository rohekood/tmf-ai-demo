package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReplyStatus(t *testing.T) {
	cases := []struct {
		code     string
		fallback int
		want     int
	}{
		{"NOT_FOUND", 422, 404},
		{"ALREADY_EXISTS", 422, 409},
		{"CONFLICT", 422, 409},
		{"INTERNAL", 409, 502},
		{"INVALID_INPUT", 409, 422},
		{"", 409, 409},
		{"", 422, 422},
		{"SOMETHING_NEW", 409, 409},
	}
	for _, c := range cases {
		if got := replyStatus(c.code, c.fallback); got != c.want {
			t.Errorf("replyStatus(%q,%d) = %d, want %d", c.code, c.fallback, got, c.want)
		}
	}
}

func TestWriteServiceReply(t *testing.T) {
	t.Run("success body is not an error", func(t *testing.T) {
		w := httptest.NewRecorder()
		if writeServiceReply(w, []byte(`{"id":"1"}`), 422) {
			t.Fatal("reported an error")
		}
		if writeServiceReply(w, []byte(`[1]`), 422) || writeServiceReply(w, []byte(`{"error":3}`), 422) {
			t.Fatal("non-envelope reported as error")
		}
		if w.Body.Len() != 0 {
			t.Errorf("wrote %q", w.Body.String())
		}
	})
	t.Run("error is JSON with code-mapped status", func(t *testing.T) {
		w := httptest.NewRecorder()
		if !writeServiceReply(w, []byte(`{"error":"nope","code":"NOT_FOUND"}`), 422) {
			t.Fatal("not reported")
		}
		if w.Code != http.StatusNotFound {
			t.Errorf("status %d", w.Code)
		}
		var resp failureResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error != "nope" || resp.CorrelationID == "" {
			t.Errorf("body %q err %v", w.Body.String(), err)
		}
		if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			t.Errorf("content type %q", w.Header().Get("Content-Type"))
		}
	})
	t.Run("no code uses the caller fallback", func(t *testing.T) {
		w := httptest.NewRecorder()
		writeServiceReply(w, []byte(`{"error":"busy"}`), http.StatusConflict)
		if w.Code != http.StatusConflict {
			t.Errorf("status %d", w.Code)
		}
	})
}

func TestWriteRPCFailure_ReplyCodeMapsStatus(t *testing.T) {
	w := httptest.NewRecorder()
	writeRPCFailure(w, "get me", &rpcReplyError{msg: "gone", code: "NOT_FOUND"})
	if w.Code != http.StatusNotFound {
		t.Errorf("status %d", w.Code)
	}
}

func TestReplyError_CarriesCode(t *testing.T) {
	err := replyError([]byte(`{"error":"x","code":"CONFLICT"}`))
	re, ok := err.(*rpcReplyError)
	if !ok || re.code != "CONFLICT" {
		t.Fatalf("got %#v", err)
	}
}

func TestPartyHandlers_ReplyCodeAndJSONBody(t *testing.T) {
	for _, tc := range []struct {
		method, path, reply string
		want                int
	}{
		{"DELETE", "/api/parties/1", `{"error":"x","code":"NOT_FOUND"}`, 404},
		{"DELETE", "/api/parties/1", `{"error":"x"}`, 409},
		{"DELETE", "/api/parties/1/purge", `{"error":"x","code":"INTERNAL"}`, 502},
		{"DELETE", "/api/parties/1/purge", `{"error":"x"}`, 422},
	} {
		mock := &MockRPCClient{}
		mock.CallRPCFunc = func(context.Context, string, string, any, map[string]any) ([]byte, error) {
			return []byte(tc.reply), nil
		}
		mux := http.NewServeMux()
		NewPartyHandler(mock).RegisterRoutes(mux)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Errorf("%s %s %s: status %d want %d", tc.method, tc.path, tc.reply, w.Code, tc.want)
		}
		var resp failureResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error != "x" {
			t.Errorf("body %q", w.Body.String())
		}
	}
}

func TestCatalogHandler_ErrorBodyIsJSON(t *testing.T) {
	mock := &MockRPCClient{}
	mock.CallRPCFunc = func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return []byte(`{"error":"name is required","code":"INVALID_INPUT"}`), nil
	}
	mux := http.NewServeMux()
	NewCatalogHandler(mock).RegisterRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/catalogs", strings.NewReader(`{}`)))
	if w.Code != 422 {
		t.Fatalf("status %d", w.Code)
	}
	var resp failureResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error != "name is required" || resp.CorrelationID == "" {
		t.Errorf("body %q", w.Body.String())
	}
}
