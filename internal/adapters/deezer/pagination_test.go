package deezer

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFetchTracksPaginatesWhenNbTracksExceedsEmbeddedPage(t *testing.T) {
	var seenPaths []string
	s := &Source{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				seenPaths = append(seenPaths, r.URL.RequestURI())
				var body string
				switch r.URL.RequestURI() {
				case "/playlist/12345":
					body = `{"title":"Big List","nb_tracks":3,"tracks":{"data":[{"title":"T1","artist":{"name":"A1"}},{"title":"T2","artist":{"name":"A2"}}]}}`
				case "/playlist/12345/tracks?index=2&limit=100":
					body = `{"data":[{"title":"T3","artist":{"name":"A3"}}]}`
				default:
					t.Fatalf("unexpected request: %s", r.URL.RequestURI())
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	info, tracks, err := s.FetchTracks(context.Background(), "https://www.deezer.com/playlist/12345", 0)
	if err != nil {
		t.Fatalf("FetchTracks error: %v", err)
	}
	if info.TrackCount != 3 || len(tracks) != 3 {
		t.Fatalf("got %d tracks (TrackCount=%d), want 3 (paths=%v)", len(tracks), info.TrackCount, seenPaths)
	}
	if tracks[2].Title != "T3" {
		t.Fatalf("third track = %q, want T3", tracks[2].Title)
	}
}
