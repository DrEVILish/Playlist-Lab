package spotify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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

	info, tracks, err := parseSpotifyEmbedHTML(html, "2pif5pGXaH6s5brgn3lTAZ")
	if err != nil {
		t.Fatalf("parseSpotifyEmbedHTML failed: %v", err)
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

	if _, _, err := parseSpotifyEmbedHTML("<html>no data</html>", "abc"); err == nil || !strings.Contains(err.Error(), "__NEXT_DATA__") {
		t.Fatalf("expected missing __NEXT_DATA__ error, got %v", err)
	}
	emptyHTML := `<script id="__NEXT_DATA__">{"props":{"pageProps":{"state":{"data":{"entity":{"name":"Empty","trackList":[]}}}}}}</script>`
	if _, _, err := parseSpotifyEmbedHTML(emptyHTML, "abc"); err == nil {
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

	info, tracks, err := fetchTracksByScraping(context.Background(), "6xwQdKQNLzVq91Bv4AKAVW")
	if err != nil {
		t.Fatalf("fetchTracksByScraping failed: %v", err)
	}
	if info.Name != "XLP" || len(tracks) != 2 {
		t.Fatalf("unexpected result: info=%+v tracks=%+v", info, tracks)
	}
}

func TestFetchTracksByScraping_EmbedShortCircuitsAt100(t *testing.T) {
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
							"name":      "100 Tracks",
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

	info, tracks, err := fetchTracksByScraping(context.Background(), "5jTkE0z8RM5ijInIHTOixF")
	if err != nil {
		t.Fatalf("fetchTracksByScraping failed: %v", err)
	}
	if info.Name != "100 Tracks" || len(tracks) != 100 {
		t.Fatalf("unexpected result: info=%+v len=%d", info, len(tracks))
	}
}
