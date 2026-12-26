package importsvc

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/matching"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

func TestFinalizeImportResultRollsBackPlexPlaylistOnDBError(t *testing.T) {
	var deleted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/playlists":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"pl-999","title":"Test"}]}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/playlists/pl-999":
			deleted.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer sqlDB.Close()

	client := plex.NewClient(srv.URL, "tok", "", "Test")
	res := &Result{
		PlaylistName: "Test",
		Matched: []matching.MatchedTrack{
			{Matched: true, PlexRatingKey: "101"},
		},
	}

	// Non-existent userID violates playlists.user_id foreign key, triggering rollback.
	_, _, err = FinalizeImportResult(sqlDB, client, "spotify", "sp-1", 999999, "srv-1", "1", res, FinalizeOpts{})
	if err == nil {
		t.Fatal("expected DB foreign-key error, got nil")
	}
	if !deleted.Load() {
		t.Fatal("expected Plex playlist pl-999 to be deleted on rollback")
	}
}

func TestFinalizeImportResultRejectsZeroMatches(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer sqlDB.Close()

	client := plex.NewClient("http://127.0.0.1:1", "tok", "", "Test")
	_, _, err = FinalizeImportResult(sqlDB, client, "spotify", "sp-1", 1, "srv-1", "1", &Result{PlaylistName: "Empty"}, FinalizeOpts{})
	if err == nil {
		t.Fatal("expected error for zero matched tracks")
	}
}
