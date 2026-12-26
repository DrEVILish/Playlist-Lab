package logging

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type trackingCloser struct {
	io.Reader
	closed bool
}

func (c *trackingCloser) Close() error {
	c.closed = true
	return nil
}

func TestTransportPreservesErrorBodyAndOmitsQuery(t *testing.T) {
	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	fullBody := `{"error":"` + strings.Repeat("x", maxLoggedBody+50) + `"}`
	closer := &trackingCloser{Reader: strings.NewReader(fullBody)}

	tr := Transport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       closer,
		}, nil
	}))

	req, _ := http.NewRequest(http.MethodGet, "https://plex.example/library/sections?X-Plex-Token=supersecret", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip error: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll error: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	if string(got) != fullBody {
		t.Fatalf("body corrupted: got len %d, want len %d", len(got), len(fullBody))
	}
	if !closer.closed {
		t.Fatal("underlying response body was not closed")
	}
	logged := logBuf.String()
	if strings.Contains(logged, "supersecret") {
		t.Fatalf("query token leaked into log output: %s", logged)
	}
	if !strings.Contains(logged, "status=401") {
		t.Fatalf("expected status=401 in log output, got: %s", logged)
	}
}
