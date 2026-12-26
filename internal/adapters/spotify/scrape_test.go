package spotify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/adapters"
)

func TestParseSpotifyEmbedHTML(t *testing.T) {
	html := `<html><head></head><body><script id="__NEXT_DATA__" type="application/json">{
		"props": {"pageProps": {"state": {"data": {"entity": {
			"name": "Singalone",
			"coverArt": {"sources": [{"url": "https://mosaic.scdn.co/640/cover.jpg"}]},
			"trackList": [
				{"title": "Candy - Radio Edit", "subtitle": "Aggro Santos,\u00a0Kimberly Wyatt"},
				{"title": "Mr Blue Sky", "subtitle": "Electric Light Orchestra"},
				{"title": "", "subtitle": "Missing Title"},
				{"title": "Missing Artist", "subtitle": ""}
			]
		}}}}}
	}</script></body></html>`

	info, tracks, rawCount, err := parseSpotifyEmbedHTML(html, "2pif5pGXaH6s5brgn3lTAZ")
	if err != nil {
		t.Fatalf("parseSpotifyEmbedHTML failed: %v", err)
	}
	if rawCount != 4 {
		t.Fatalf("rawCount = %d, want 4", rawCount)
	}
	if info.ID != "spotify-2pif5pGXaH6s5brgn3lTAZ" || info.Name != "Singalone" {
		t.Fatalf("unexpected playlist info: %+v", info)
	}
	if info.CoverURL != "https://mosaic.scdn.co/640/cover.jpg" || info.TrackCount != 2 {
		t.Fatalf("unexpected metadata: %+v", info)
	}
	if len(tracks) != 2 {
		t.Fatalf("len(tracks) = %d, want 2", len(tracks))
	}
	if tracks[0].Artist != "Aggro Santos, Kimberly Wyatt" {
		t.Fatalf("nbsp not normalized in artist: %q", tracks[0].Artist)
	}
	if tracks[1].Title != "Mr Blue Sky" || tracks[1].Artist != "Electric Light Orchestra" {
		t.Fatalf("unexpected second track: %+v", tracks[1])
	}

	if _, _, _, err := parseSpotifyEmbedHTML("<html>no data</html>", "abc"); err == nil || !strings.Contains(err.Error(), "__NEXT_DATA__") {
		t.Fatalf("expected missing __NEXT_DATA__ error, got %v", err)
	}
	emptyHTML := `<script id="__NEXT_DATA__">{"props":{"pageProps":{"state":{"data":{"entity":{"name":"Empty","trackList":[]}}}}}}</script>`
	if _, _, _, err := parseSpotifyEmbedHTML(emptyHTML, "abc"); err == nil {
		t.Fatal("expected error for empty trackList")
	}
}

func TestFetchTracksByScraping_EmbedShortCircuitsUnder100(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<script id="__NEXT_DATA__" type="application/json">{
			"props":{"pageProps":{"state":{"data":{"entity":{
				"name":"XLP",
				"trackList":[
					{"title":"Bass Head","subtitle":"Bassnectar"},
					{"title":"Mr Blue Sky","subtitle":"Electric Light Orchestra"}
				]
			}}}}}
		}</script>`))
	}))
	defer srv.Close()

	prev := embedBaseURL
	embedBaseURL = srv.URL + "/"
	defer func() { embedBaseURL = prev }()

	browserCalled := false
	prevBrowser := browserScrapeFn
	browserScrapeFn = func(ctx context.Context, playlistID string) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
		browserCalled = true
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("should not be called")
	}
	defer func() { browserScrapeFn = prevBrowser }()

	info, tracks, err := fetchTracksByScraping(context.Background(), "6xwQdKQNLzVq91Bv4AKAVW")
	if err != nil {
		t.Fatalf("fetchTracksByScraping failed: %v", err)
	}
	if browserCalled {
		t.Fatal("browserScrapeFn should not be called when embed returns < 100 tracks")
	}
	if info.Name != "XLP" || len(tracks) != 2 {
		t.Fatalf("unexpected result: info=%+v tracks=%+v", info, tracks)
	}
}

func TestFetchTracksByScraping_EscalatesToBrowserAt100(t *testing.T) {
	trackList := make([]map[string]string, 100)
	for i := range trackList {
		trackList[i] = map[string]string{
			"title":    fmt.Sprintf("Track %d", i+1),
			"subtitle": "Artist",
		}
	}
	payload := map[string]any{
		"props": map[string]any{
			"pageProps": map[string]any{
				"state": map[string]any{
					"data": map[string]any{
						"entity": map[string]any{
							"name":      "137 Tracks",
							"coverArt":  map[string]any{"sources": []map[string]string{{"url": "https://mosaic.scdn.co/640/cover.jpg"}}},
							"trackList": trackList,
						},
					},
				},
			},
		},
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<script id="__NEXT_DATA__" type="application/json">` + string(rawJSON) + `</script>`))
	}))
	defer srv.Close()

	prev := embedBaseURL
	embedBaseURL = srv.URL + "/"
	defer func() { embedBaseURL = prev }()

	// Case 1: Browser scrape succeeds with >100 tracks and preserves embed cover art.
	fullTracks := make([]adapters.TrackInfo, 137)
	for i := range fullTracks {
		fullTracks[i] = adapters.TrackInfo{Title: fmt.Sprintf("Track %d", i+1), Artist: "Artist"}
	}
	prevBrowser := browserScrapeFn
	browserScrapeFn = func(ctx context.Context, playlistID string) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
		return adapters.PlaylistInfo{ID: "spotify-" + playlistID, Name: "137 Tracks", TrackCount: len(fullTracks)}, fullTracks, nil
	}
	defer func() { browserScrapeFn = prevBrowser }()

	info, tracks, err := fetchTracksByScraping(context.Background(), "5jTkE0z8RM5ijInIHTOixF")
	if err != nil {
		t.Fatalf("fetchTracksByScraping failed: %v", err)
	}
	if info.Name != "137 Tracks" || len(tracks) != 137 || info.CoverURL != "https://mosaic.scdn.co/640/cover.jpg" {
		t.Fatalf("unexpected result: info=%+v len=%d", info, len(tracks))
	}

	// Case 2: a failed browser read must not pass off the first 100
	// tracks as the whole playlist - a refresh would delete the rest.
	browserScrapeFn = func(ctx context.Context, playlistID string) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("browser timeout")
	}
	if _, tracks, err = fetchTracksByScraping(context.Background(), "5jTkE0z8RM5ijInIHTOixF"); err == nil {
		t.Fatalf("browser failure returned %d tracks as if complete", len(tracks))
	}

	// Case 3: 100 raw embed entries with one blank track (99 parsed) must still
	// escalate to the browser so tracks after #100 are not silently dropped.
	trackList[50] = map[string]string{"title": "", "subtitle": "Removed"}
	rawJSON2, _ := json.Marshal(payload)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<script id="__NEXT_DATA__" type="application/json">` + string(rawJSON2) + `</script>`))
	}))
	defer srv2.Close()
	embedBaseURL = srv2.URL + "/"
	escalated := false
	browserScrapeFn = func(ctx context.Context, playlistID string) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
		escalated = true
		return adapters.PlaylistInfo{ID: "spotify-" + playlistID, Name: "137 Tracks", TrackCount: len(fullTracks)}, fullTracks, nil
	}
	_, tracks, err = fetchTracksByScraping(context.Background(), "5jTkE0z8RM5ijInIHTOixF")
	if err != nil || !escalated || len(tracks) != 137 {
		t.Fatalf("escalated=%v len=%d err=%v, want browser escalation with 137 tracks", escalated, len(tracks), err)
	}
}
