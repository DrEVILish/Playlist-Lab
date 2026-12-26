package logging

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const maxLoggedBody = 300

type transport struct{ base http.RoundTripper }

// Transport logs failed outgoing requests to Plex, Deezer, Spotify and the
// other services. Query strings and headers are left out: they carry tokens.
func Transport(base http.RoundTripper) http.RoundTripper { return transport{base} }

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp.StatusCode < 400 {
		return resp, nil
	}
	attrs := []any{"component", "outbound", "method", req.Method, "host", req.URL.Host, "path", req.URL.Path,
		"durationMs", time.Since(start).Milliseconds()}
	if err != nil {
		level := slog.LevelWarn
		if errors.Is(err, context.Canceled) {
			level = slog.LevelDebug
		}
		slog.Log(req.Context(), level, "outgoing request failed", append(attrs, "error", err)...)
		return resp, err
	}

	// Other 4xx answers are routine (a deleted playlist, an unknown track).
	level := slog.LevelDebug
	switch {
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusUnauthorized,
		resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusTooManyRequests:
		level = slog.LevelWarn
	}
	if !slog.Default().Enabled(req.Context(), level) {
		return resp, nil
	}
	attrs = append(attrs, "status", resp.StatusCode)
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "json") || strings.HasPrefix(ct, "text/plain") {
		head, _ := io.ReadAll(io.LimitReader(resp.Body, maxLoggedBody))
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
		attrs = append(attrs, "response", string(head))
	}
	slog.Log(req.Context(), level, "outgoing request rejected", attrs...)
	return resp, nil
}
