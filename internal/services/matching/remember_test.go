package matching

import (
	"testing"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/db/dbtest"
)

func TestRememberMatchesSkipsGuesses(t *testing.T) {
	sqlDB := dbtest.New(t)
	u, err := db.CreateUser(sqlDB, "u1", "tester", "tok", "")
	if err != nil {
		t.Fatal(err)
	}
	RememberMatches(sqlDB, u.ID, []MatchedTrack{
		{Title: "Creep", Artist: "Radiohead", Matched: true, PlexRatingKey: "exact", PlexTitle: "creep", PlexArtist: "Radiohead", Score: 100},
		{Title: "Lucky", Artist: "Radiohead", Matched: true, PlexRatingKey: "live-title", PlexTitle: "Lucky (Live)", PlexArtist: "Radiohead", Score: 100},
		{Title: "No Surprises", Artist: "Radiohead", Matched: true, PlexRatingKey: "live-album", PlexTitle: "No Surprises", PlexArtist: "Radiohead", Score: 65},
		{Title: "Hurt", Artist: "Nine Inch Nails", Matched: true, PlexRatingKey: "cover", PlexTitle: "Hurt", PlexArtist: "Johnny Cash", Score: 100},
	})
	got, err := db.GetUserManualMatches(sqlDB, u.ID)
	if err != nil || len(got) != 1 || got[0].PlexRatingKey != "exact" {
		t.Fatalf("remembered %+v, %v, want only the exact match", got, err)
	}
}
