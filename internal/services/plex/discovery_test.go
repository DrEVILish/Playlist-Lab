package plex

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGetPopularArtistKeysAndFilterBuilders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/sections/1/all" || r.URL.Query().Get("type") != "8" {
			t.Fatalf("unexpected request: %s", r.URL.RequestURI())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"MediaContainer": map[string]any{
				"totalSize": 3,
				"Metadata": []map[string]any{
					{"ratingKey": "10", "title": "Popular Artist", "ratingCount": 42000},
					{"ratingKey": "11", "title": "Obscure Artist", "ratingCount": 0},
					{"ratingKey": "12", "title": "Another Popular", "ratingCount": 5},
				},
			},
		})
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	got, err := c.GetPopularArtistKeys("1")
	if err != nil {
		t.Fatalf("GetPopularArtistKeys error: %v", err)
	}
	if !got["10"] || got["11"] || !got["12"] || len(got) != 2 {
		t.Fatalf("GetPopularArtistKeys = %v, want {10:true, 12:true}", got)
	}

	// Verify appendOrFilter & appendExcludeFilter syntax.
	or := appendOrFilter(nil, []string{"artist.genre"}, []string{"Rock", "Jazz"})
	if joined := strings.Join(or, "&"); !strings.Contains(joined, "push=1") || !strings.Contains(joined, "or=1") || !strings.Contains(joined, "pop=1") {
		t.Fatalf("appendOrFilter unexpected output: %q", joined)
	}
	excl := appendExcludeFilter(nil, []string{"artist.genre"}, []string{"Pop"})
	if joined := strings.Join(excl, "&"); !strings.Contains(joined, "artist.genre!=Pop") {
		t.Fatalf("appendExcludeFilter unexpected output: %q", joined)
	}
}
