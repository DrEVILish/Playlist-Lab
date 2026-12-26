package scrapers

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGetJSONDeezerErrorsAndQuotaRetry(t *testing.T) {
	orig := httpClient
	t.Cleanup(func() { httpClient = orig })

	t.Run("retries once on quota code 4", func(t *testing.T) {
		calls := 0
		httpClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				body := `{"error":{"code":4,"message":"Quota limit exceeded"}}`
				if calls == 2 {
					body = `{"ok":true}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
				}, nil
			}),
		}
		var out struct {
			OK bool `json:"ok"`
		}
		if err := getJSON("https://api.deezer.com/chart", &out); err != nil {
			t.Fatalf("expected retry to succeed, got %v", err)
		}
		if !out.OK || calls != 2 {
			t.Fatalf("got ok=%v calls=%d, want true and 2", out.OK, calls)
		}
	})

	t.Run("returns error on non-quota deezer api error", func(t *testing.T) {
		calls := 0
		httpClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":800,"message":"no data"}}`)),
					Header:     make(http.Header),
				}, nil
			}),
		}
		var out map[string]any
		err := getJSON("https://api.deezer.com/chart", &out)
		if err == nil || !strings.Contains(err.Error(), "deezer api error 800") {
			t.Fatalf("expected deezer api error 800, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("expected 1 call (no retry), got %d", calls)
		}
	})
}
