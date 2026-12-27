package http

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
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
		if writeServiceReply(w, "do thing", []byte(`{"id":"1"}`), 422) {
			t.Fatal("reported an error")
		}
		if writeServiceReply(w, "do thing", []byte(`[1]`), 422) || writeServiceReply(w, "do thing", []byte(`{"error":3}`), 422) {
			t.Fatal("non-envelope reported as error")
		}
		if w.Body.Len() != 0 {
			t.Errorf("wrote %q", w.Body.String())
		}
	})
	t.Run("error is JSON with code-mapped status", func(t *testing.T) {
		w := httptest.NewRecorder()
		if !writeServiceReply(w, "do thing", []byte(`{"error":"nope","code":"NOT_FOUND"}`), 422) {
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
		writeServiceReply(w, "do thing", []byte(`{"error":"busy"}`), http.StatusConflict)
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

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestWriteServiceReply_LogsReplyWithCorrelationID(t *testing.T) {
	buf := captureLogs(t)
	w := httptest.NewRecorder()
	writeServiceReply(w, "create party", []byte(`{"error":"bad attachment","code":"INVALID_INPUT"}`), 500)

	var resp failureResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.CorrelationID == "" {
		t.Fatalf("body %q err %v", w.Body.String(), err)
	}
	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("log %q: %v", buf.String(), err)
	}
	if entry["correlation_id"] != resp.CorrelationID || entry["operation"] != "create party" ||
		entry["code"] != "INVALID_INPUT" || entry["status"] != float64(422) {
		t.Errorf("log entry %v does not match body id %q", entry, resp.CorrelationID)
	}
}

func TestWriteBadRequest_JSONBodyAndLog(t *testing.T) {
	buf := captureLogs(t)
	w := httptest.NewRecorder()
	writeBadRequest(w, "ID is required")
	if w.Code != http.StatusBadRequest || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Errorf("status %d content type %q", w.Code, w.Header().Get("Content-Type"))
	}
	var resp failureResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error != "ID is required" || resp.CorrelationID == "" {
		t.Errorf("body %q err %v", w.Body.String(), err)
	}
	if !strings.Contains(buf.String(), resp.CorrelationID) {
		t.Errorf("log %q lacks id", buf.String())
	}
}

func TestErrorLogLevelByStatus(t *testing.T) {
	cases := []struct {
		name  string
		write func(w http.ResponseWriter)
		want  string
	}{
		{"400 bad request is info", func(w http.ResponseWriter) { writeBadRequest(w, "ID is required") }, "INFO"},
		{"404 reply is info", func(w http.ResponseWriter) {
			writeServiceReply(w, "get party", []byte(`{"error":"gone","code":"NOT_FOUND"}`), 422)
		}, "INFO"},
		{"409 reply is info", func(w http.ResponseWriter) {
			writeServiceReply(w, "create party", []byte(`{"error":"dup","code":"CONFLICT"}`), 422)
		}, "INFO"},
		{"422 reply is info", func(w http.ResponseWriter) {
			writeServiceReply(w, "create party", []byte(`{"error":"bad","code":"INVALID_INPUT"}`), 409)
		}, "INFO"},
		{"502 reply is warn", func(w http.ResponseWriter) {
			writeServiceReply(w, "create party", []byte(`{"error":"boom","code":"INTERNAL"}`), 422)
		}, "WARN"},
		{"5xx fallback is warn", func(w http.ResponseWriter) {
			writeServiceReply(w, "create party", []byte(`{"error":"boom"}`), http.StatusInternalServerError)
		}, "WARN"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf := captureLogs(t)
			w := httptest.NewRecorder()
			c.write(w)
			var resp failureResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.CorrelationID == "" {
				t.Fatalf("body %q err %v", w.Body.String(), err)
			}
			var entry map[string]any
			if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
				t.Fatalf("log %q: %v", buf.String(), err)
			}
			if entry["level"] != c.want || entry["correlation_id"] != resp.CorrelationID {
				t.Errorf("level %v id %v, want %s and %q", entry["level"], entry["correlation_id"], c.want, resp.CorrelationID)
			}
		})
	}
}
