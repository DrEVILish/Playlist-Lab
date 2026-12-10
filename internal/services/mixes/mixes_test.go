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

func TestApplyClientSideFilters_RecencyAndAlbumTitles(t *testing.T) {
	now := time.Now().Unix()
	tracks := []plex.Track{
		{
			RatingKey:    "match",
			ParentTitle:  "Abbey Road (Deluxe)",
			LastViewedAt: now - 2*86400,
			AddedAt:      now - 3*86400,
		},
		{
			RatingKey:    "stale-play",
			ParentTitle:  "Abbey Road",
			LastViewedAt: now - 40*86400,
			AddedAt:      now - 3*86400,
		},
		{
			RatingKey:    "old-add",
			ParentTitle:  "Abbey Road",
			LastViewedAt: now - 2*86400,
			AddedAt:      now - 40*86400,
		},
		{
			RatingKey:    "wrong-album",
			ParentTitle:  "Let It Be",
			LastViewedAt: now - 2*86400,
			AddedAt:      now - 3*86400,
		},
	}

	got := applyClientSideFilters(tracks, CustomMixSettings{
		PlayedInLastDays: 7,
		AddedInLastDays:  7,
		AlbumTitles:      []string{"abbey road"},
	})
	if len(got) != 1 || got[0].RatingKey != "match" {
		t.Fatalf("got %+v, want only track %q", got, "match")
	}

	notPlayed := applyClientSideFilters(tracks, CustomMixSettings{
		NotPlayedInLastDays: 14,
		AlbumTitles:         []string{"abbey"},
	})
	if len(notPlayed) != 1 || notPlayed[0].RatingKey != "stale-play" {
		t.Fatalf("NotPlayedInLastDays got %+v, want stale-play", notPlayed)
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
