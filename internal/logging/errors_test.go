package logging

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{AddSource: true, ReplaceAttr: redactAttr})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestCheckedErrorsNameTheCallersLine(t *testing.T) {
	buf := captureLog(t)
	fail := func() (int, error) { return 7, errors.New("disk full") }

	if got := Value(fail()); got != 7 {
		t.Fatalf("Value = %d, want 7", got)
	}
	Check(errors.New("other"))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want 2:\n%s", len(lines), buf)
	}
	for _, l := range lines {
		if !strings.Contains(l, "caller=logging/errors_test.go:") {
			t.Errorf("line does not name the caller: %s", l)
		}
	}

	buf.Reset()
	Check(nil)
	Check(sql.ErrNoRows)
	if buf.Len() != 0 {
		t.Fatalf("logged something that is not a failure: %s", buf)
	}
}

func TestTransportLogsRejectionsWithoutTokens(t *testing.T) {
	buf := captureLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			return
		}
		http.Error(w, strings.Repeat("x", 400), http.StatusForbidden)
	}))
	client := &http.Client{Transport: Transport(http.DefaultTransport)}

	get := func(path string) string {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path+"?X-Plex-Token=querysecret", nil)
		req.Header.Set("Authorization", "Bearer headersecret")
		resp, err := client.Do(req)
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	get("/ok")
	if buf.Len() != 0 {
		t.Fatalf("logged a request that worked: %s", buf)
	}
	if body := get("/lib"); len(body) != 401 {
		t.Fatalf("caller got %d bytes, want the whole 401", len(body))
	}
	srv.Close()
	get("/gone")

	out := buf.String()
	if !strings.Contains(out, "path=/lib") || !strings.Contains(out, "status=403") || !strings.Contains(out, "path=/gone") {
		t.Fatalf("failures not logged:\n%s", out)
	}
	if strings.Contains(out, "secret") {
		t.Fatalf("a token reached the log:\n%s", out)
	}
}
