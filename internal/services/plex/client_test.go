package plex

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// BuildTrackURI/BuildLibraryURI produce the server://<id>/... URIs Plex
// expects on every playlist create/merge/clone/share call - a subtly wrong
// format here breaks the whole app silently (Plex just 400s the mutation).
func TestBuildTrackURI(t *testing.T) {
	got := BuildTrackURI("abc123", "999")
	want := "server://abc123/com.plexapp.plugins.library/library/metadata/999"
	if got != want {
		t.Fatalf("BuildTrackURI() = %q, want %q", got, want)
	}
}

func TestClient_BuildLibraryURI(t *testing.T) {
	c := &Client{ClientID: "fallback-id"}

	t.Run("prefers machine identifier when given", func(t *testing.T) {
		got := c.BuildLibraryURI("5", "machine-id")
		want := "server://machine-id/com.plexapp.plugins.library/library/sections/5"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("falls back to client ID when no machine identifier", func(t *testing.T) {
		got := c.BuildLibraryURI("5", "")
		want := "server://fallback-id/com.plexapp.plugins.library/library/sections/5"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestClient_BuildTrackURI(t *testing.T) {
	c := &Client{ClientID: "fallback-id"}

	t.Run("prefers machine identifier when given", func(t *testing.T) {
		got := c.BuildTrackURI("42", "machine-id")
		want := "server://machine-id/com.plexapp.plugins.library/library/metadata/42"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("falls back to client ID when no machine identifier", func(t *testing.T) {
		got := c.BuildTrackURI("42", "")
		want := "server://fallback-id/com.plexapp.plugins.library/library/metadata/42"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

// ResolveToken: a server-specific access token (present when the server was
// merely shared with the user) must win over the account token - using the
// account token against a shared server sends the user into an unbreakable
// re-login loop (see the doc comment on ResolveToken in client.go).
func TestResolveToken(t *testing.T) {
	cases := []struct {
		name              string
		userToken         string
		serverAccessToken string
		want              string
	}{
		{"server access token wins when both present", "user-tok", "server-tok", "server-tok"},
		{"falls back to user token when no server token", "user-tok", "", "user-tok"},
		{"empty when neither present", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveToken(tc.userToken, tc.serverAccessToken); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGetPlaylistTracksLoadsEveryPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Plex-Container-Start") {
		case "", "0":
			w.Write([]byte(`{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"first","playlistItemID":1}]}}`))
		case "1":
			w.Write([]byte(`{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"last","playlistItemID":2}]}}`))
		default:
			http.Error(w, "wrong offset", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	client := NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	got, err := client.GetPlaylistTracks("playlist")
	if err != nil || len(got) != 2 || got[1].RatingKey != "last" {
		t.Fatalf("want both pages in order, got %v, %v", got, err)
	}
}

func TestSearchLibraryItemsFiltersEveryPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Plex-Container-Start") {
		case "", "0":
			w.Write([]byte(`{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"skip","Genre":[{"tag":"Other"}]}]}}`))
		case "1":
			w.Write([]byte(`{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"keep","Genre":[{"tag":"Comedy"}]}]}}`))
		default:
			http.Error(w, "wrong offset", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	client := NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	got, err := client.SearchLibraryItems("1", 1, LibraryFilterOptions{Genres: []string{"Comedy"}})
	if err != nil || len(got) != 1 || got[0].RatingKey != "keep" {
		t.Fatalf("want a matching item on the second page, got %v, %v", got, err)
	}
}

func TestGetPlaylists_ReturnsOver50WithoutDefault50Header(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Plex-Container-Size"); got == "50" {
			t.Fatalf("unexpected default X-Plex-Container-Size: 50 on %s", r.URL.Path)
		}
		meta := make([]string, 60)
		for i := range meta {
			meta[i] = fmt.Sprintf(`{"ratingKey":"pl-%d","title":"Playlist %d"}`, i+1, i+1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[%s]}}`, strings.Join(meta, ","))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	got, err := client.GetPlaylists()
	if err != nil {
		t.Fatalf("GetPlaylists: %v", err)
	}
	if len(got) != 60 {
		t.Fatalf("len(GetPlaylists) = %d, want 60", len(got))
	}
}

func TestGetTracksWithAdvancedFilters_RandomSortAndPagedClientFilters(t *testing.T) {
	var sawRandomSort bool
	var starts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "sort=random") {
			sawRandomSort = true
		}
		start := r.Header.Get("X-Plex-Container-Start")
		starts = append(starts, start)
		switch start {
		case "", "0":
			// First page has 1 matching label ("rk-1") plus duplicate "rk-1" and 1 non-matching label.
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":2000,"Metadata":[{"ratingKey":"rk-1","parentStudio":"Sub Pop"},{"ratingKey":"rk-1","parentStudio":"Sub Pop"},{"ratingKey":"rk-skip","parentStudio":"Other Label"}]}}`))
		case "3":
			// Second page adds two more matches; limit=2 should stop at 2!
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":2000,"Metadata":[{"ratingKey":"rk-2","parentStudio":"Sub Pop"},{"ratingKey":"rk-3","parentStudio":"Sub Pop"}]}}`))
		default:
			t.Fatalf("unexpected paging offset %q", start)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	got, err := client.GetTracksWithAdvancedFilters("1", AdvancedFilterOptions{
		Genres: []string{"Rock"},
		Labels: []string{"Sub Pop"},
		SortBy: "random",
		Limit:  2,
	})
	if err != nil {
		t.Fatalf("GetTracksWithAdvancedFilters: %v", err)
	}
	if !sawRandomSort {
		t.Fatal("expected sort=random in Plex query")
	}
	if len(starts) != 2 {
		t.Fatalf("expected 2 pages fetched to fill limit=2, got %v", starts)
	}
	if len(got) != 2 {
		t.Fatalf("got %d tracks, want 2 deduplicated matches (%+v)", len(got), got)
	}
}

func TestGetTracksWithAdvancedFilters_SendsStylesExcludesAndRequiredGenresServerSide(t *testing.T) {
	var seenQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"rk-1"}]}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	got, err := client.GetTracksWithAdvancedFilters("1", AdvancedFilterOptions{
		Styles:         []string{"Shoegaze"},
		RequiredGenres: []string{"Rock", "Indie"},
		ExcludeGenres:  []string{"Country"},
		ExcludeStyles:  []string{"Disco"},
		ExcludeMoods:   []string{"Angry"},
		Limit:          10,
	})
	if err != nil || len(got) != 1 {
		t.Fatalf("GetTracksWithAdvancedFilters = (%+v, %v), want 1 track", got, err)
	}
	for _, want := range []string{
		"artist.style=Shoegaze", "album.style=Shoegaze",
		"artist.genre=Rock", "album.genre=Rock",
		"artist.genre=Indie", "album.genre=Indie",
		"artist.genre!=Country", "album.genre!=Country",
		"artist.style!=Disco", "album.style!=Disco",
		"track.mood!=Angry", "album.mood!=Angry",
	} {
		if !strings.Contains(seenQuery, want) {
			t.Errorf("query %q missing expected server-side filter %q", seenQuery, want)
		}
	}
}

func TestGetTracksDetails_BatchesAndPreservesOrder(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"k2","title":"Two"},{"ratingKey":"k1","title":"One"}]}}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	got, err := c.GetTracksDetails([]string{"k1", "k2", "missing"})
	if err != nil {
		t.Fatalf("GetTracksDetails: %v", err)
	}
	if len(paths) != 1 || paths[0] != "/library/metadata/k1,k2,missing" {
		t.Fatalf("paths = %v, want 1 batched call", paths)
	}
	if len(got) != 2 || got[0].RatingKey != "k1" || got[1].RatingKey != "k2" {
		t.Fatalf("got = %+v, want [k1, k2] in caller order", got)
	}
}

func TestSearchLibraryItems_ParentYearForMusicVsYearForMovie(t *testing.T) {
	var seenMusicQuery, seenMovieQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "type=10") {
			seenMusicQuery = r.URL.RawQuery
		} else {
			seenMovieQuery = r.URL.RawQuery
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":0,"Metadata":[]}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	if _, err := client.SearchLibraryItems("1", 10, LibraryFilterOptions{YearFrom: 1990, YearTo: 1999}); err != nil {
		t.Fatalf("music search: %v", err)
	}
	if _, err := client.SearchLibraryItems("2", 1, LibraryFilterOptions{YearFrom: 1990, YearTo: 1999}); err != nil {
		t.Fatalf("movie search: %v", err)
	}
	if !strings.Contains(seenMusicQuery, "parentYear>=1990") || !strings.Contains(seenMusicQuery, "parentYear<=1999") {
		t.Fatalf("music query %q missing parentYear bounds", seenMusicQuery)
	}
	if !strings.Contains(seenMovieQuery, "year>=1990") || !strings.Contains(seenMovieQuery, "year<=1999") {
		t.Fatalf("movie query %q missing year bounds", seenMovieQuery)
	}
}

func TestSearchByTitleOnly_Requests200ContainerSize(t *testing.T) {
	var gotSize string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSize = r.Header.Get("X-Plex-Container-Size")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "token", "client-id", "Playlist Lab")
	if _, err := client.searchByTitleOnly("1", "Test Track"); err != nil {
		t.Fatalf("searchByTitleOnly: %v", err)
	}
	if gotSize != "200" {
		t.Fatalf("X-Plex-Container-Size = %q, want 200", gotSize)
	}
}

func TestSearchLibraryItems_KeepsTracksTaggedOnlyOnTheArtist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"untagged"}]}}`))
	}))
	defer srv.Close()
	got, err := NewClient(srv.URL, "token", "client-id", "Playlist Lab").SearchLibraryItems("1", 10, LibraryFilterOptions{Genres: []string{"Rock"}, Moods: []string{"Chill"}})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v, want the track Plex matched", got, err)
	}
}
