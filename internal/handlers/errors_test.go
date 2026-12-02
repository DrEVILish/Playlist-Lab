package handlers

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLogFailuresRecordsMessageForRejectedRequests(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	h := LogFailures(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad":
			http.Error(w, "playlist not found on server", http.StatusBadGateway)
		case "/missing":
			http.Error(w, "nope", http.StatusNotFound)
		default:
			w.Write([]byte("ok"))
		}
	}))
	for _, p := range []string{"/bad", "/missing", "/ok"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, p, nil))
	}

	out := buf.String()
	if !strings.Contains(out, "request failed") || !strings.Contains(out, "playlist not found on server") || !strings.Contains(out, "status=502") {
		t.Fatalf("5xx not logged with its message:\n%s", out)
	}
	if strings.Contains(out, "/missing") || strings.Contains(out, "/ok") {
		t.Fatalf("404/200 should not be logged:\n%s", out)
	}
}

func TestClientErrorEndpointLogsAndIgnoresEmptyOrInvalid(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	// Invalid JSON and empty payload are silently accepted (204) without logging.
	for _, body := range []string{`{bad`, `{}`} {
		rec := httptest.NewRecorder()
		clientError(rec, httptest.NewRequest(http.MethodPost, "/client-errors", strings.NewReader(body)))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("body %q: status = %d, want 204", body, rec.Code)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("unexpected log for empty/invalid body: %s", buf.String())
	}

	// Valid report logs a warning with kind, message, page, source.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/client-errors", strings.NewReader(`{"kind":"script","message":"boom","page":"/settings","source":"app.js:12"}`))
	clientError(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("valid report: status = %d, want 204", rec.Code)
	}
	out := buf.String()
	if !strings.Contains(out, "client error") || !strings.Contains(out, "boom") || !strings.Contains(out, "/settings") {
		t.Fatalf("expected client error log, got:\n%s", out)
	}
}
