package matching

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/db/dbtest"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

// A download Plex files under a different artist (a renamed band) fails the
// match gate; reconcile still finds it by file path, inserts it, and
// remembers the match so later refreshes don't miss it again.
func TestReconcileMatchesDownloadByFilePath(t *testing.T) {
	for _, tc := range []struct {
		name      string
		file      *DownloadedFile
		wantFound bool
	}{
		{"by file path", &DownloadedFile{RelPath: "hard life/hard life - 01 - pockets/hard life - 01 - pockets.flac", Title: "pockets"}, true},
		{"other file", &DownloadedFile{RelPath: "hard life/elsewhere/pockets.flac", Title: "pockets"}, false},
		{"no file", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := dbtest.New(t)
			user, err := db.CreateUser(sqlDB, "plex-1", "tester", "tok", "")
			if err != nil {
				t.Fatal(err)
			}
			pl, err := db.CreatePlaylistRowForServer(sqlDB, user.ID, "srv1", "pl1", "Mix", "spotify", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AddMissingTracks(sqlDB, user.ID, pl.ID, []db.NewMissingTrack{{Title: "pockets", Artist: "hard life", Source: "spotify"}}); err != nil {
				t.Fatal(err)
			}
			missing, _ := db.GetUserMissingTracks(sqlDB, user.ID)
			if len(missing) != 1 {
				t.Fatalf("missing tracks = %d, want 1", len(missing))
			}

			var added bool
			plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPut && r.URL.Path == "/playlists/pl1/items":
					added = true
					_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
				case r.URL.Path == "/library/sections/3/all" && r.URL.Query().Get("track.title") != "":
					_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"t1","type":"track","title":"pockets","grandparentTitle":"Totally Different","Media":[{"Part":[{"file":"/mnt/music/hard life/hard life - 01 - pockets/hard life - 01 - pockets.flac"}]}]}]}}`))
				default:
					_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
				}
			}))
			defer plexSrv.Close()

			ReconcileMissingTrack(sqlDB, notifications.NewStore(), ReconcileOptions{
				UserID: user.ID,
				ReconcileTarget: ReconcileTarget{MissingTrackID: missing[0].ID,
					ServerURL: plexSrv.URL, PlexToken: "tok", LibraryID: "3", ServerClientID: "srv1"},
				MaxAttempts: 1, PollInterval: time.Millisecond, WaitingDetail: func(int, int) string { return "" },
				File: tc.file,
			})

			left, _ := db.GetUserMissingTracks(sqlDB, user.ID)
			if found := len(left) == 0; found != tc.wantFound {
				t.Fatalf("resolved = %v, want %v", found, tc.wantFound)
			}
			if added != tc.wantFound {
				t.Fatalf("added to playlist = %v, want %v", added, tc.wantFound)
			}
			matches, _ := db.GetUserManualMatches(sqlDB, user.ID)
			remembered := len(matches) == 1 && matches[0].PlexRatingKey == "t1" && strings.EqualFold(matches[0].Artist, "hard life")
			if remembered != tc.wantFound {
				t.Fatalf("remembered = %v (%+v), want %v", remembered, matches, tc.wantFound)
			}
		})
	}
}
