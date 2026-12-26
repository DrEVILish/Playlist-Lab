package mixes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/services/lastfm"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

// TestMapBatchedPreservesOrder is the one ponytail self-check for this
// package's trickiest bit of non-trivial logic: mapBatched must return
// results in input order even though it runs each batch concurrently.
func TestMapBatchedPreservesOrder(t *testing.T) {
	in := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	out := mapBatched(in, 3, func(i int) int { return i * 2 })
	for i, v := range out {
		if v != i*2 {
			t.Fatalf("mapBatched[%d] = %d, want %d", i, v, i*2)
		}
	}
}

func TestCeilDiv(t *testing.T) {
	cases := [][3]int{{10, 3, 4}, {9, 3, 3}, {1, 5, 1}, {0, 5, 0}}
	for _, c := range cases {
		if got := ceilDiv(c[0], c[1]); got != c[2] {
			t.Errorf("ceilDiv(%d,%d) = %d, want %d", c[0], c[1], got, c[2])
		}
	}
}

func TestHasAnyIsCaseInsensitive(t *testing.T) {
	tags := []plex.Tag{{Tag: "Rock"}, {Tag: "Jazz"}}
	if !hasAny(tags, lowerSet([]string{"ROCK"})) {
		t.Fatal("expected case-insensitive match on Rock")
	}
	if hasAny(tags, lowerSet([]string{"pop"})) {
		t.Fatal("expected no match on Pop")
	}
}

func TestKeepMatchingAsksPlexAndKeepsOrder(t *testing.T) {
	var query string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		query = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"a"},{"ratingKey":"c"}]}}`))
	}))
	defer srv.Close()
	p := plex.NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	tracks := func() []plex.Track { return []plex.Track{{RatingKey: "c"}, {RatingKey: "b"}, {RatingKey: "a"}} }

	got, err := keepMatching(p, "1", tracks(), CustomMixSettings{Genres: []string{"Rock"}, ArtistNames: []string{"X"}, TrackCount: 1, SortBy: "random"})
	if err != nil || len(got) != 2 || got[0].RatingKey != "c" || got[1].RatingKey != "a" {
		t.Fatalf("got %+v, %v, want c then a", got, err)
	}
	if !strings.Contains(query, "artist.genre=Rock") || strings.Contains(query, "artist.title") {
		t.Fatalf("query = %q", query)
	}
	calls = 0
	if got, err = keepMatching(p, "1", tracks(), CustomMixSettings{
		TrackCount: 1, SortBy: "random", Genres: []string{}, Moods: []string{}, ExcludeGenres: []string{},
	}); err != nil || len(got) != 3 || calls != 0 {
		t.Fatalf("no filters (empty slices): got %d tracks, %v, after %d requests, want all 3 and no request", len(got), err, calls)
	}
	zero := 0
	played := []plex.Track{{RatingKey: "never"}, {RatingKey: "today", ViewCount: 9, LastViewedAt: time.Now().Unix()}}
	if got, err = keepMatching(p, "1", played, CustomMixSettings{NotPlayedInLastDays: 30, MaxPlayCount: &zero}); err != nil || len(got) != 1 || got[0].RatingKey != "never" || calls != 0 {
		t.Fatalf("not played recently / maxPlay=0: got %+v, %v, calls=%d, want only never-played with 0 Plex requests", got, err, calls)
	}
}

func TestGenerateDeepCutsMix_ForwardsServerSideFilters(t *testing.T) {
	var seenQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"dc-1","viewCount":2,"userRating":8}]}}`))
	}))
	defer srv.Close()

	svc := New()
	res, err := svc.GenerateDeepCutsMix(srv.URL, "tok", "1", DeepCutsSettings{
		TrackCount:   10,
		MaxPlayCount: 3,
		MinRating:    6,
	})
	if err != nil {
		t.Fatalf("GenerateDeepCutsMix: %v", err)
	}
	if len(res.TrackKeys) != 1 || res.TrackKeys[0] != "dc-1" {
		t.Fatalf("unexpected TrackKeys: %+v", res.TrackKeys)
	}
	if !strings.Contains(seenQuery, "viewCount<=3") || !strings.Contains(seenQuery, "userRating>=6") {
		t.Fatalf("query %q missing viewCount<=3 or userRating>=6", seenQuery)
	}
}

func TestGenerateCustomMix_YearFilterDoesNotTriggerPopularOptimization(t *testing.T) {
	lastfmHit := false
	lfmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastfmHit = true
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer lfmSrv.Close()
	defer lastfm.SetAPIBaseForTest(lfmSrv.URL + "/")()

	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"yr-1","parentYear":2005}]}}`))
	}))
	defer plexSrv.Close()

	svc := New()
	res, err := svc.GenerateCustomMix(plexSrv.URL, "tok", "1", CustomMixSettings{
		TrackCount:        10,
		ReleasedAfterYear: 2000,
		PopularTracksOnly: false,
	}, nil)
	if err != nil {
		t.Fatalf("GenerateCustomMix: %v", err)
	}
	if lastfmHit {
		t.Fatal("Last.fm must not be queried when PopularTracksOnly is false")
	}
	if len(res.TrackKeys) != 1 || res.TrackKeys[0] != "yr-1" {
		t.Fatalf("unexpected TrackKeys: %+v", res.TrackKeys)
	}
}

func TestGenreBlendRequiresEveryGenreFromPlex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rock, jazz := strings.Contains(r.URL.RawQuery, "artist.genre=Rock"), strings.Contains(r.URL.RawQuery, "artist.genre=Jazz")
		var keys []string
		if rock {
			keys = append(keys, `{"ratingKey":"rock"}`)
		}
		if jazz {
			keys = append(keys, `{"ratingKey":"jazz"}`)
		}
		keys = append(keys, `{"ratingKey":"both"}`)
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` + strings.Join(keys, ",") + `]}}`))
	}))
	defer srv.Close()
	res, err := New().GenerateGenreBlendMix(srv.URL, "tok", "1", GenreBlendSettings{Genres: []string{"Rock", "Jazz"}, TrackCount: 10, RequireAllGenres: true})
	if err != nil || len(res.TrackKeys) != 1 || res.TrackKeys[0] != "both" {
		t.Fatalf("got %+v, %v, want only the track Plex lists under both genres", res.TrackKeys, err)
	}
}

func TestLimitPerArtistAlbum(t *testing.T) {
	tracks := []plex.Track{
		{RatingKey: "1", GrandparentRatingKey: "a1", ParentTitle: "Album 1"},
		{RatingKey: "2", GrandparentRatingKey: "a1", ParentTitle: "Album 1"},
		{RatingKey: "3", GrandparentRatingKey: "a1", ParentTitle: "Album 2"},
		{RatingKey: "4", GrandparentRatingKey: "a2", ParentTitle: "Album 1"},
	}
	got := LimitPerArtistAlbum(tracks, 2, 1)
	if len(got) != 3 || got[0].RatingKey != "1" || got[1].RatingKey != "3" || got[2].RatingKey != "4" {
		t.Fatalf("LimitPerArtistAlbum(2, 1) = %+v, want [1, 3, 4]", got)
	}
}
