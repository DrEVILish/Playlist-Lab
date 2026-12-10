package lastfmsource

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/drevilish/playlist-lab/internal/services/lastfm"
)

func TestFetchTracks_PropagatesAPIErrorInsteadOfErrNoTracks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":33,"message":"Pro Required"}`))
	}))
	defer srv.Close()
	defer lastfm.SetAPIBaseForTest(srv.URL + "/")()

	src := NewSource()
	for _, u := range []string{
		"https://www.last.fm/charts/top-tracks",
		"https://www.last.fm/charts/top-artists",
		"https://www.last.fm/tag/pop",
		"https://www.last.fm/charts/top-tags",
	} {
		_, _, err := src.FetchTracks(context.Background(), u, 1)
		if err == nil {
			t.Fatalf("%s: expected error", u)
		}
		if errors.Is(err, ErrNoTracks) {
			t.Fatalf("%s: expected *lastfm.APIError, got generic ErrNoTracks", u)
		}
		var apiErr *lastfm.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != 33 {
			t.Fatalf("%s: expected *lastfm.APIError(33), got %T: %v", u, err, err)
		}
	}
}
