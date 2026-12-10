package lastfm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAPIError33_SurfacesProRequiredMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":33,"message":"Pro Required - The owner of this API key must have an active Pro subscription to call this method"}`))
	}))
	defer srv.Close()
	defer SetAPIBaseForTest(srv.URL + "/")()

	_, err := GetTopTracksErr(context.Background(), 10)
	if err == nil {
		t.Fatal("expected error for Last.fm error code 33")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 33 {
		t.Fatalf("expected *APIError code 33, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "LASTFM_API_KEY") || !strings.Contains(err.Error(), "Pro") {
		t.Fatalf("expected actionable Pro/LASTFM_API_KEY error message, got %q", err.Error())
	}
}

func TestSetAPIKey_OverridesQueryParam(t *testing.T) {
	var seenKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.URL.Query().Get("api_key")
		_, _ = w.Write([]byte(`{"tracks":{"track":[{"name":"Song","artist":{"name":"Artist"}}]}}`))
	}))
	defer srv.Close()
	defer SetAPIBaseForTest(srv.URL + "/")()

	SetAPIKey("custom-pro-key")
	defer SetAPIKey("")

	tracks, err := GetTagTopTracksErr(context.Background(), "pop", 5)
	if err != nil {
		t.Fatalf("GetTagTopTracksErr failed: %v", err)
	}
	if seenKey != "custom-pro-key" {
		t.Fatalf("api_key query param = %q, want custom-pro-key", seenKey)
	}
	if len(tracks) != 1 || tracks[0].Title != "Song" || tracks[0].Artist != "Artist" {
		t.Fatalf("unexpected tracks: %+v", tracks)
	}
}

func TestGet_ScrubsAPIKeyFromTransportError(t *testing.T) {
	const secretKey = "super-secret-lastfm-key"
	SetAPIKey(secretKey)
	defer SetAPIKey("")

	// Unroutable local port guarantees *url.Error from net/http.Client.Do.
	defer SetAPIBaseForTest("http://127.0.0.1:1/")()

	_, err := GetTopTracksErr(context.Background(), 5)
	if err == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "api_key=") {
		t.Fatalf("lastfm error leaked secret query param: %q", err.Error())
	}
}
