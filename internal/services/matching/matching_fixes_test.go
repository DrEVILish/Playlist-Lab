package matching

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/drevilish/playlist-lab/internal/services/plex"
)

func TestPreferNonCompilationDoesNotMaskVersionPenalties(t *testing.T) {
	settings := DefaultSettings() // PreferNonCompilation = true, MinMatchScore = 0.8 (80)
	live := plex.Track{Title: "Comfortably Numb (Live)", GrandparentTitle: "Pink Floyd", ParentTitle: "Pulse"}
	spedUp := plex.Track{Title: "Comfortably Numb (Sped Up)", GrandparentTitle: "Pink Floyd", ParentTitle: "The Wall"}
	studio := plex.Track{Title: "Comfortably Numb", GrandparentTitle: "Pink Floyd", ParentTitle: "The Wall"}

	liveScore := ScorePlexCandidate("Comfortably Numb", "Pink Floyd", live, settings)
	spedUpScore := ScorePlexCandidate("Comfortably Numb", "Pink Floyd", spedUp, settings)
	studioScore := ScorePlexCandidate("Comfortably Numb", "Pink Floyd", studio, settings)

	if liveScore.Score >= 80 {
		t.Fatalf("live version on artist album should score below 80, got Score=%v RankScore=%v", liveScore.Score, liveScore.RankScore)
	}
	if spedUpScore.Score >= 80 {
		t.Fatalf("sped-up version on artist album should score below 80, got Score=%v RankScore=%v", spedUpScore.Score, spedUpScore.RankScore)
	}
	if studioScore.Score != 100 || studioScore.RankScore <= liveScore.RankScore {
		t.Fatalf("studio should score 100 and outrank live: studio=%+v live=%+v", studioScore, liveScore)
	}
}

func TestContainsWholeWordRejectsShortFalsePositives(t *testing.T) {
	for _, pair := range [][2]string{
		{"lover", "love"},
		{"train", "rain"},
		{"start", "star"},
		{"asia", "sia"},
		{"hair", "air"},
	} {
		if containsWholeWord(pair[0], pair[1]) || containsWholeWord(pair[1], pair[0]) {
			t.Errorf("containsWholeWord falsely matched %q and %q", pair[0], pair[1])
		}
	}
	if !containsWholeWord("believing", "believin") {
		t.Errorf("expected contraction fallback to match believing/believin")
	}
}

func TestWordOverlapDoesNotDoubleCountRepeatedWords(t *testing.T) {
	settings := DefaultSettings()
	got := calculateMatchScore("La La La La", "Artist", "La Vida Loca", "Artist", settings)
	// titleScore should be 1/4*80 = 20 (not 80), artistScore = 100 -> 20*0.7 + 100*0.3 = 44
	if got >= 60 {
		t.Fatalf("repeated-word title inflated score to %v, want < 60", got)
	}
}

func TestOrdinaryAlbumTitlesNotPenalizedAsLiveOrRemix(t *testing.T) {
	settings := DefaultSettings()
	studio := plex.Track{Title: "Violet", GrandparentTitle: "Hole", ParentTitle: "Live Through This"}
	scored := ScorePlexCandidate("Violet", "Hole", studio, settings)
	if scored.Score != 100 {
		t.Fatalf("studio track on album 'Live Through This' was penalized: got Score=%v", scored.Score)
	}

	realLive := plex.Track{Title: "Violet", GrandparentTitle: "Hole", ParentTitle: "MTV Unplugged"}
	liveScored := ScorePlexCandidate("Violet", "Hole", realLive, settings)
	if liveScored.Score >= 80 {
		t.Fatalf("track on 'MTV Unplugged' should be penalized below 80, got Score=%v", liveScored.Score)
	}
}

func TestRememberedMatchMapIncludesAlbumlessFallback(t *testing.T) {
	m := BuildRememberedMatchMap([]RememberedMatch{
		{Title: "Bohemian Rhapsody", Artist: "Queen", Album: "A Night at the Opera (Deluxe)", PlexRatingKey: "rk-1"},
	})
	if got := m[RememberedMatchKey("Bohemian Rhapsody", "Queen", "")]; got != "rk-1" {
		t.Fatalf("album-less fallback key = %q, want rk-1", got)
	}
}

func TestMusicBrainzLiveCheckerPenalizesUnmarkedLiveTrack(t *testing.T) {
	SetLiveChecker(func(mbid string) bool { return mbid == "live-mbid-1" })
	t.Cleanup(func() { SetLiveChecker(nil) })

	mux := http.NewServeMux()
	mux.HandleFunc("/library/sections/1/all", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"MediaContainer": map[string]any{"Metadata": []map[string]any{{"ratingKey": "a1", "title": "Pink Floyd"}}},
		})
	})
	mux.HandleFunc("/library/metadata/a1/allLeaves", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("includeGuids") != "1" {
			t.Errorf("expected includeGuids=1 on allLeaves query, got %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"MediaContainer": map[string]any{"Metadata": []map[string]any{
				{"ratingKey": "live-1", "title": "Comfortably Numb", "grandparentTitle": "Pink Floyd", "parentTitle": "Pulse", "guid": "plex://track/1", "Guid": []map[string]string{{"id": "mbid://live-mbid-1"}}},
			}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := plex.NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	match, err := FindBestMatch(Track{Title: "Comfortably Numb", Artist: "Pink Floyd"}, client, "1", DefaultSettings())
	if err != nil {
		t.Fatalf("FindBestMatch: %v", err)
	}
	if match == nil || match.Score >= 80 {
		t.Fatalf("unmarked live track flagged by MusicBrainz should score < 80, got %+v", match)
	}
}

func TestLowRatedTrackDeprioritizedOnRankScoreAndLosslessPreferred(t *testing.T) {
	settings := DefaultSettings()
	oneStar := plex.Track{Title: "Time", GrandparentTitle: "Pink Floyd", ParentTitle: "DSOTM", UserRating: 2.0}
	unrated := plex.Track{Title: "Time", GrandparentTitle: "Pink Floyd", ParentTitle: "DSOTM"}
	oneStarScore := ScorePlexCandidate("Time", "Pink Floyd", oneStar, settings)
	unratedScore := ScorePlexCandidate("Time", "Pink Floyd", unrated, settings)
	if oneStarScore.Score != 100 {
		t.Fatalf("single-copy 1-star track should still clear MinMatchScore (Score=%v)", oneStarScore.Score)
	}
	if oneStarScore.RankScore >= unratedScore.RankScore {
		t.Fatalf("unrated track should outrank 1-star track: oneStar=%v unrated=%v", oneStarScore.RankScore, unratedScore.RankScore)
	}

	s1 := ScoredCandidate{RankScore: 150, PlexBitrate: 320}
	s2 := ScoredCandidate{RankScore: 150, PlexBitrate: 900}
	if !IsPreferredCandidate(unrated, s2, unrated, s1) {
		t.Fatalf("higher bitrate should win on identical RankScore")
	}
}

func TestDistinctTrackArtistDoesNotBypassGateViaAlbumArtist(t *testing.T) {
	settings := DefaultSettings()
	// Compilation/album whose GrandparentTitle matches the source artist,
	// but OriginalTitle names a completely different track artist.
	candidate := plex.Track{
		RatingKey:        "comp-1",
		Title:            "One More Time",
		GrandparentTitle: "Daft Punk",
		OriginalTitle:    "Cover Band",
		ParentTitle:      "Daft Punk Tribute",
	}
	source := Track{Title: "One More Time", Artist: "Daft Punk"}

	gate := EvaluateMatchGate(source, candidate, settings)
	if !gate.HasDistinctTrackArtist {
		t.Fatal("expected HasDistinctTrackArtist=true")
	}
	if gate.ArtistGateMatches {
		t.Fatalf("expected ArtistGateMatches=false when distinct trackArtist differs, got %+v", gate)
	}
	if gate.AnyArtistMatches {
		t.Fatalf("expected AnyArtistMatches=false when distinct trackArtist differs, got %+v", gate)
	}

	scored := ScorePlexCandidate(source.Title, source.Artist, candidate, settings)
	// Compilation without trusted artist match should receive the -40 penalty.
	if scored.Score >= 80 {
		t.Fatalf("expected untrusted distinct-track-artist candidate to be penalized, got score=%.1f", scored.Score)
	}
}

func TestFindPlexCandidates_ParentheticalOnlyTitleDoesNotSendEmptyFilter(t *testing.T) {
	var sawEmptyTitle bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Has("track.title") && r.URL.Query().Get("track.title") == "" {
			sawEmptyTitle = true
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"k1","title":"(Coffee's For Closers)","grandparentTitle":"Fall Out Boy"}]}}`))
	}))
	defer srv.Close()

	settings := DefaultSettings()
	settings.StrictSearch = true
	client := plex.NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	got, err := FindPlexCandidates(Track{Title: "(Coffee's For Closers) (Album Version)", Artist: "Fall Out Boy"}, client, "1", settings)
	if err != nil {
		t.Fatalf("FindPlexCandidates returned error: %v", err)
	}
	if sawEmptyTitle {
		t.Fatal("FindPlexCandidates sent an empty track.title filter to Plex")
	}
	if len(got) == 0 {
		t.Fatal("expected candidate for parenthetical-only title")
	}
}

// A combined multi-artist credit ("Mike Posner, Gigamesh") names no Plex
// artist, so candidate search must also try the lead artist on its own.
func TestFindBestMatch_MultiArtistCreditSearchesLeadArtist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		if r.URL.Path == "/library/sections/1/all" && q.Get("type") == "10" && q.Get("artist.title") == "Mike Posner" {
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"k1","title":"Cooler Than Me (single mix)","grandparentTitle":"Mike Posner","parentTitle":"31 Minutes to Takeoff"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
	}))
	defer srv.Close()

	client := plex.NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	match, err := FindBestMatch(Track{Title: "Cooler Than Me - Single Mix", Artist: "Mike Posner, Gigamesh"}, client, "1", DefaultSettings())
	if err != nil {
		t.Fatalf("FindBestMatch: %v", err)
	}
	if match == nil || match.RatingKey != "k1" || match.Score < 80 {
		t.Fatalf("expected the lead-artist track to match, got %+v", match)
	}
}

// Plex often has Japanese artists in kana, family name first; Spotify
// credits the romaji given name first.
func TestKanaArtistInReversedNameOrderMatches(t *testing.T) {
	settings := DefaultSettings()
	source := Track{Title: "あーーっす！", Artist: "Hiroshi Kitadani"}
	candidate := plex.Track{RatingKey: "k1", Title: "あーーっす！", GrandparentTitle: "きただにひろし", ParentTitle: "あーーっす！"}
	if gate := EvaluateMatchGate(source, candidate, settings); !gate.Passes {
		t.Fatalf("gate rejected kana artist in reversed order: %+v", gate)
	}
	if s := ScorePlexCandidate(source.Title, source.Artist, candidate, settings); s.Score < 80 {
		t.Fatalf("score = %.0f, want >= 80", s.Score)
	}
	if kanaArtistMatches("Hiroshi Tanaka", "きただにひろし") {
		t.Fatal("a different romaji name must not match")
	}
}

// A short title found inside a longer one is a different song; a trailing
// qualifier on the same title is not.
func TestTitlesMatchRequiresLeadingContainment(t *testing.T) {
	s := DefaultSettings()
	for _, c := range []struct {
		src, plex string
		want      bool
	}{
		{"JESUS IS ALIVE (feat. LOST & FOUND)", "ALIVE", false},
		{"Miami 2 Ibiza - Swedish House Mafia vs. Tinie Tempah", "Mafia", false},
		{"Cooler Than Me - Single Mix", "Cooler Than Me (single mix)", true},
		{"Fairytale of New York (feat. Kirsty MacColl) - Edit", "Fairytale of New York", true},
		{"Stayin' Alive - Remastered Version", "Alive", false},
		{"WITHOUT YOU", "YOU", false},
		{"Water", "Holy Water", false},
		{"Radiohead - Creep", "Creep", true},
		{"Blur - Parklife (HD)", "Parklife", true},
		{"オトノケ - Otonoke", "Otonoke", true},
		{"Creep - Radio Edit", "Creep", true},
		{"Song - Live", "Live", false},
		{"Guitar Man", "The Guitar Man", true},
		{"Relax, Take It Easy", "Relax (Take It Easy)", true},
		{"Sexual Healing", "(Sexual) Healing", true},
	} {
		if got := titlesMatch(c.src, c.plex, s); got != c.want {
			t.Errorf("titlesMatch(%q, %q) = %v, want %v", c.src, c.plex, got, c.want)
		}
	}
}
