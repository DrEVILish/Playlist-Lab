package plex

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchTrack_PunctuationOnlyTitleDoesNotMatchEntireCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case q.Get("type") == "8":
			// Artist lookup
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"art-1","title":"Radiohead"}]}}`))
		case strings.Contains(r.URL.Path, "/library/metadata/art-1/allLeaves"):
			// Artist's full track catalog
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[
				{"ratingKey":"t-1","title":"Creep","grandparentTitle":"Radiohead"},
				{"ratingKey":"t-2","title":"Karma Police","grandparentTitle":"Radiohead"}
			]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	tracks, err := client.SearchTrack("", "1", "Radiohead", "!!!")
	if err != nil {
		t.Fatalf("SearchTrack: %v", err)
	}
	if len(tracks) != 0 {
		t.Fatalf("punctuation-only title matched %d catalog tracks (%+v), want 0", len(tracks), tracks)
	}
}

func TestSearchTrackComplete_StrictTolerates400OnOriginalTitleButFails500(t *testing.T) {
	t.Run("tolerates 400 on track.originalTitle and falls through to title-only", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			q := r.URL.Query()
			if q.Get("track.originalTitle") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if q.Get("type") == "10" && q.Get("artist.title") == "" && q.Get("track.title") != "" {
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"t-9","title":"Yellow","grandparentTitle":"Coldplay"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		}))
		defer srv.Close()

		client := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
		tracks, err := client.SearchTrackComplete("", "1", "Coldplay", "Yellow")
		if err != nil {
			t.Fatalf("SearchTrackComplete: %v", err)
		}
		if len(tracks) != 1 || tracks[0].RatingKey != "t-9" {
			t.Fatalf("tracks = %+v, want [t-9]", tracks)
		}
	})

	t.Run("propagates 500 on track.originalTitle in strict mode", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("track.originalTitle") != "" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		}))
		defer srv.Close()

		client := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
		if _, err := client.SearchTrackComplete("", "1", "Coldplay", "Yellow"); err == nil {
			t.Fatal("expected error when track.originalTitle returns 500 in strict mode")
		}
	})
}

func TestDiscovery_NegativeLimitAndSonicContainerSize(t *testing.T) {
	var seenContainerSize string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/nearest") {
			seenContainerSize = r.Header.Get("X-Plex-Container-Size")
		}
		if r.URL.Path == "/library/metadata/seed-1" {
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"seed-1","title":"Seed"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "tok", "cid", "Playlist Lab")

	// Negative limit must not panic in make([]Track, 0, limit).
	if _, err := client.GetStalePlayedTracks("1", 30, -5, true); err != nil {
		t.Fatalf("GetStalePlayedTracks(-5): %v", err)
	}

	// GetSonicallySimilarTracks with Limit > 50 must forward X-Plex-Container-Size.
	if _, err := client.GetSonicallySimilarTracks("seed-1", "1", SonicSimilarOptions{Limit: 120}); err != nil {
		t.Fatalf("GetSonicallySimilarTracks: %v", err)
	}
	if seenContainerSize != "120" {
		t.Fatalf("X-Plex-Container-Size = %q, want %q", seenContainerSize, "120")
	}
}
