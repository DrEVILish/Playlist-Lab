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
	maxPlays := 3
	res, err := svc.GenerateDeepCutsMix(srv.URL, "tok", "1", DeepCutsSettings{
		TrackCount:   10,
		MaxPlayCount: &maxPlays,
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

	// MaxPlayCount = 0 must filter to unplayed tracks, not treat 0 as unlimited.
	zero := 0
	res0, err := svc.GenerateDeepCutsMix(srv.URL, "tok", "1", DeepCutsSettings{
		TrackCount:   10,
		MaxPlayCount: &zero,
	})
	if err != nil {
		t.Fatalf("GenerateDeepCutsMix(0): %v", err)
	}
	if !strings.Contains(seenQuery, "viewCount<=0") || len(res0.TrackKeys) != 0 {
		t.Fatalf("MaxPlayCount=0: query=%q keys=%v, want viewCount<=0 and 0 keys", seenQuery, res0.TrackKeys)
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
	var calls int
	var seenQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		seenQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"both"}]}}`))
	}))
	defer srv.Close()
	res, err := New().GenerateGenreBlendMix(srv.URL, "tok", "1", GenreBlendSettings{Genres: []string{"Rock", "Jazz"}, TrackCount: 10, RequireAllGenres: true})
	if err != nil || len(res.TrackKeys) != 1 || res.TrackKeys[0] != "both" {
		t.Fatalf("got %+v, %v, want only the track Plex lists under both genres", res.TrackKeys, err)
	}
	if calls != 1 {
		t.Fatalf("Plex calls = %d, want 1 combined AND query", calls)
	}
	if strings.Count(seenQuery, "push=1") != 2 || !strings.Contains(seenQuery, "artist.genre=Rock") || !strings.Contains(seenQuery, "artist.genre=Jazz") {
		t.Fatalf("query = %q, want two separate push/pop genre clauses", seenQuery)
	}
}

func TestDailyWorkoutAndKeepMatchingEdgeCases(t *testing.T) {
	// Daily Mix with RelatedTracks=0 and RediscoveryTracks=0 must not trigger Plex default limits.
	var hitSimilar, hitStale bool
	dSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/nearest") || strings.Contains(r.URL.Path, "/similar"):
			hitSimilar = true
		case strings.Contains(r.URL.RawQuery, "sort=lastViewedAt:asc"):
			hitStale = true
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"r1","lastViewedAt":9999999999}]}}`))
		}
	}))
	defer dSrv.Close()
	res, err := New().GenerateDailyMix(dSrv.URL, "tok", "1", DailyMixSettings{RecentTracks: 5, RelatedTracks: 0, RediscoveryTracks: 0, RediscoveryDays: 30})
	if err != nil || len(res.TrackKeys) != 1 || hitSimilar || hitStale {
		t.Fatalf("DailyMix(0 related/rediscovery): res=%+v err=%v hitSimilar=%v hitStale=%v", res, err, hitSimilar, hitStale)
	}

	// Negative limits must not panic.
	if r, err := New().GenerateDailyMix(dSrv.URL, "tok", "1", DailyMixSettings{RecentTracks: -5, RelatedTracks: -2, RediscoveryTracks: -1}); err != nil || r.TrackCount != 0 {
		t.Fatalf("DailyMix(negative): res=%+v err=%v", r, err)
	}

	// Workout Mix respects TrackCount even when Warmup+Peak+Cooldown exceeds it.
	wSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var items []string
		for i := 0; i < 30; i++ {
			items = append(items, `{"ratingKey":"w`+string(rune('a'+i%26))+string(rune('0'+i/26))+`","musicAnalysis":{"tempo":`+strings.Repeat("1", 1)+`00}}`)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` + strings.Join(items, ",") + `]}}`))
	}))
	defer wSrv.Close()
	wRes, err := New().GenerateWorkoutMix(wSrv.URL, "tok", "1", WorkoutMixSettings{TrackCount: 10, WarmupTracks: 5, PeakTracks: 20, CooldownTracks: 5})
	if err != nil || wRes.TrackCount > 10 {
		t.Fatalf("WorkoutMix(TrackCount=10): count=%d err=%v, want <= 10", wRes.TrackCount, err)
	}

	// keepMatching evaluates track-level filters in memory with zero Plex calls.
	plexCalls := 0
	kmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plexCalls++
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
	}))
	defer kmSrv.Close()
	p := plex.NewClient(kmSrv.URL, "tok", "cid", "Playlist Lab")
	cands := []plex.Track{
		{RatingKey: "old-low", ParentYear: 1995, UserRating: 4},
		{RatingKey: "new-high", ParentYear: 2022, UserRating: 9},
	}
	filtered, err := keepMatching(p, "1", cands, CustomMixSettings{ReleasedAfterYear: 2010, MinRating: 8})
	if err != nil || plexCalls != 0 || len(filtered) != 1 || filtered[0].RatingKey != "new-high" {
		t.Fatalf("keepMatching track-level: filtered=%+v err=%v plexCalls=%d, want [new-high] with 0 Plex calls", filtered, err, plexCalls)
	}

	// MinSampleRate is not present on Plex's track Media JSON, so keepMatching must delegate it to Plex.
	var srQuery string
	srSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[{"ratingKey":"new-high"}]}}`))
	}))
	defer srSrv.Close()
	pSR := plex.NewClient(srSrv.URL, "tok", "cid", "Playlist Lab")
	srCands := []plex.Track{{RatingKey: "old-low"}, {RatingKey: "new-high"}}
	srFiltered, err := keepMatching(pSR, "1", srCands, CustomMixSettings{MinSampleRate: 48000})
	if err != nil || len(srFiltered) != 1 || srFiltered[0].RatingKey != "new-high" || !strings.Contains(srQuery, "sampleRate>=48000") {
		t.Fatalf("keepMatching MinSampleRate: filtered=%+v err=%v query=%q", srFiltered, err, srQuery)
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
