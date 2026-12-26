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

func TestSearchArtistAndArtistFirstPreferExactMatchOverSubstring(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		raw := r.URL.RawQuery
		switch {
		case strings.Contains(raw, "artist.title=="):
			// Simulate Plex exact lookup returning empty so fallback substring path is exercised too.
			if strings.Contains(raw, "artist.title==Air") {
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"art-air","title":"Air"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		case strings.Contains(raw, "artist.title=Sia"):
			// Alphabetical substring results put "Asia" before "Sia".
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"art-asia","title":"Asia"},{"ratingKey":"art-sia","title":"Sia"}]}}`))
		case strings.Contains(r.URL.Path, "/library/metadata/art-sia/allLeaves"):
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"t-chandelier","title":"Chandelier","grandparentTitle":"Sia"}]}}`))
		case strings.Contains(r.URL.Path, "/library/metadata/art-asia/allLeaves"):
			t.Errorf("searchByArtistFirst fetched wrong artist Asia instead of Sia")
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	air, err := client.SearchArtist("1", "Air")
	if err != nil || air == nil || air.RatingKey != "art-air" {
		t.Fatalf("SearchArtist(Air) = (%+v, %v), want art-air via exact query", air, err)
	}
	sia, err := client.SearchArtist("1", "Sia")
	if err != nil || sia == nil || sia.RatingKey != "art-sia" {
		t.Fatalf("SearchArtist(Sia) = (%+v, %v), want art-sia over Asia", sia, err)
	}
	tracks, err := client.SearchTrack("", "1", "Sia", "Chandelier")
	if err != nil || len(tracks) != 1 || tracks[0].RatingKey != "t-chandelier" {
		t.Fatalf("SearchTrack(Sia, Chandelier) = (%+v, %v), want t-chandelier", tracks, err)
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

// Album children carry librarySectionID only on the container; the
// library filter must not drop them.
func TestSearchHubKeepsAlbumHubTracksInLibrary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hubs/search":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Hub":[{"type":"album","Metadata":[{"ratingKey":"a1","key":"/library/metadata/a1/children","title":"あーーっす！","librarySectionID":3}]}]}}`))
		case "/library/metadata/a1/children":
			_, _ = w.Write([]byte(`{"MediaContainer":{"librarySectionID":3,"Metadata":[{"ratingKey":"t1","title":"あーーっす！","grandparentTitle":"きただにひろし"}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok", "cid", "Test")
	got, err := c.SearchTrack("あーーっす", "3", "", "")
	if err != nil {
		t.Fatalf("SearchTrack: %v", err)
	}
	if len(got) != 1 || got[0].RatingKey != "t1" {
		t.Fatalf("got %+v, want the album's track", got)
	}
}

func TestFindTrackByFileMatchesPathSuffix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/library/sections/3/all" || r.URL.Query().Get("track.title") != "pockets" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[
			{"ratingKey":"old","title":"pockets","Media":[{"Part":[{"file":"/mnt/music/hard life/pockets/hard life - 01 - pockets.flac"}]}]},
			{"ratingKey":"new","title":"pockets","Media":[{"Part":[{"file":"/mnt/music/hard life/hard life - 01 - pockets/hard life - 01 - pockets.flac"}]}]}]}}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok", "cid", "Test")
	got, err := c.FindTrackByFile("3", "pockets", "hard life/hard life - 01 - pockets/hard life - 01 - pockets.flac")
	if err != nil || got == nil || got.RatingKey != "new" {
		t.Fatalf("got %+v, %v; want the track at that path", got, err)
	}
	// A suffix must start at a path separator, not mid-name.
	got, err = c.FindTrackByFile("3", "pockets", "life - 01 - pockets/hard life - 01 - pockets.flac")
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want no match", got, err)
	}
}
