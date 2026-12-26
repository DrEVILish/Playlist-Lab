package billboard

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchTracksErrorsOnEmptyChartData(t *testing.T) {
	orig := httpClient
	t.Cleanup(func() { httpClient = orig })

	httpClient = &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"date":"2026-01-01","data":[]}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	_, _, err := NewSource().FetchTracks(context.Background(), "https://www.billboard.com/charts/hot-100/", 0)
	if err == nil || !strings.Contains(err.Error(), "no tracks") {
		t.Fatalf("expected error on empty Billboard data, got %v", err)
	}
}
