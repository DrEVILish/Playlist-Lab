package matching

import (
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

	settings := DefaultSettings()
	unmarkedLive := plex.Track{
		Title:            "Comfortably Numb",
		GrandparentTitle: "Pink Floyd",
		ParentTitle:      "Pulse",
		PrimaryGuid:      "mbid://live-mbid-1",
	}
	scored := ScorePlexCandidate("Comfortably Numb", "Pink Floyd", unmarkedLive, settings)
	if scored.Score >= 80 {
		t.Fatalf("unmarked live track flagged by MusicBrainz should score < 80, got %v", scored.Score)
	}
}

func TestLowRatedTrackPenalizedAndLosslessPreferredOnTie(t *testing.T) {
	settings := DefaultSettings()
	oneStar := plex.Track{Title: "Time", GrandparentTitle: "Pink Floyd", ParentTitle: "DSOTM", UserRating: 2.0}
	unrated := plex.Track{Title: "Time", GrandparentTitle: "Pink Floyd", ParentTitle: "DSOTM"}
	if ScorePlexCandidate("Time", "Pink Floyd", oneStar, settings).Score >= 80 {
		t.Fatalf("1-star track should be penalized below 80")
	}
	if ScorePlexCandidate("Time", "Pink Floyd", unrated, settings).Score != 100 {
		t.Fatalf("unrated studio track should score 100")
	}

	s1 := ScoredCandidate{RankScore: 150, PlexBitrate: 320}
	s2 := ScoredCandidate{RankScore: 150, PlexBitrate: 900}
	if !IsPreferredCandidate(unrated, s2, unrated, s1) {
		t.Fatalf("higher bitrate should win on identical RankScore")
	}
}
