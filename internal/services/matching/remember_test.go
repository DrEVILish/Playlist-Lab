package matching

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/db/dbtest"
	"github.com/drevilish/playlist-lab/internal/services/plex"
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

func TestMatchOneTrackRejectsRememberedWrongTypeOrLibrary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/metadata/999":
			// Same numeric ID on another server happens to be a movie in section 2.
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"999","type":"movie","librarySectionID":2,"title":"Wrong Movie"}]}}`))
		case "/library/metadata/888":
			// Track in a different library section (section 5 vs requested section 1).
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"888","type":"track","librarySectionID":5,"title":"Creep","grandparentTitle":"Radiohead"}]}}`))
		default:
			if strings.Contains(r.URL.RawQuery, "type=8") {
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"art-1","title":"Radiohead"}]}}`))
				return
			}
			if strings.Contains(r.URL.Path, "/library/metadata/art-1/allLeaves") {
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"real-1","type":"track","librarySectionID":1,"title":"Creep","grandparentTitle":"Radiohead"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		}
	}))
	defer srv.Close()

	client := plex.NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	for _, badKey := range []string{"999", "888"} {
		remembered := map[string]string{RememberedMatchKey("Creep", "Radiohead", ""): badKey}
		got, err := matchOneTrack(Track{Title: "Creep", Artist: "Radiohead"}, client, "1", DefaultSettings(), remembered)
		if err != nil {
			t.Fatalf("matchOneTrack(badKey=%s): %v", badKey, err)
		}
		if !got.Matched || got.PlexRatingKey != "real-1" {
			t.Fatalf("badKey=%s: got %+v, want fallback fresh match real-1", badKey, got)
		}
	}
}
