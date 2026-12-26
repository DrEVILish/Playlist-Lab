package handlers

import (
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

func TestDistinctSourcesIncludesMergedConstituents(t *testing.T) {
	rows := []playlistRow{
		{
			Source: "merged",
			Sources: []db.PlaylistSource{
				{Source: "spotify", SourceURL: "https://open.spotify.com/playlist/1"},
				{Source: "deezer", SourceURL: "https://www.deezer.com/playlist/2"},
			},
		},
		{Source: "plex"},
	}
	got := distinctSources(rows)
	want := []string{"deezer", "merged", "plex", "spotify"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("distinctSources = %v, want %v", got, want)
	}
}

func TestMergeRejectsDuplicateIDs(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedUserServer(t, sqlDB, user.ID, "http://127.0.0.1:1")

	notifs := notifications.NewStore()
	h := &PlaylistsHandler{
		DB:            sqlDB,
		Tmpl:          nopTemplates(),
		Notifications: notifs,
		Queue:         actionqueue.New(notifs),
	}
	router := testRouter(sqlDB, http.MethodPost, "/playlists/merge", h.merge)
	body := url.Values{"id": {"123", "123"}, "targetName": {"Combined"}}.Encode()
	rec := authedRequest(t, sqlDB, router, user, http.MethodPost, "/playlists/merge", body, "application/x-www-form-urlencoded")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for duplicate playlist IDs; body=%s", rec.Code, rec.Body.String())
	}
}

func TestAddAndDeleteSourceLifecycle(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedUserServer(t, sqlDB, user.ID, "http://127.0.0.1:1")
	srv, _ := db.GetUserMusicServer(sqlDB, user.ID)
	pl, err := db.CreatePlaylistRowForServer(sqlDB, user.ID, srv.ServerClientID, "plex-99", "My List", "plex", "")
	if err != nil {
		t.Fatalf("CreatePlaylistRowForServer: %v", err)
	}

	h := &PlaylistsHandler{DB: sqlDB, PlexAuth: &auth.PlexClient{ClientID: "cid"}, Tmpl: nopTemplates()}
	addRouter := testRouter(sqlDB, http.MethodPost, "/playlists/{plexId}/sources", h.addSource)
	delRouter := testRouter(sqlDB, http.MethodDelete, "/playlists/{plexId}/sources/{sourceId}", h.deleteSource)

	// Invalid / non-HTTP URL rejected.
	bad := url.Values{"sourceUrl": {"ftp://open.spotify.com/playlist/1"}}.Encode()
	rec := authedRequest(t, sqlDB, addRouter, user, http.MethodPost, "/playlists/plex-99/sources", bad, "application/x-www-form-urlencoded")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad url status = %d, want 400", rec.Code)
	}

	// Add 1st valid source -> promotes to merged with 1 playlist_sources row.
	good := url.Values{"sourceUrl": {"https://open.spotify.com/playlist/abc"}, "name": {"Spot"}}.Encode()
	rec = authedRequest(t, sqlDB, addRouter, user, http.MethodPost, "/playlists/plex-99/sources", good, "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		t.Fatalf("add source status = %d; body=%s", rec.Code, rec.Body.String())
	}
	srcs, _ := db.GetPlaylistSources(sqlDB, pl.ID)
	if len(srcs) != 2 || srcs[0].Source != db.SourceHandAdded || srcs[1].Source != "spotify" {
		t.Fatalf("sources = %+v, want the existing tracks protected plus 1 spotify source", srcs)
	}

	// Deleting the last source reverts playlist.Source back to "plex" (not stuck as "merged").
	rec = authedRequest(t, sqlDB, delRouter, user, http.MethodDelete, "/playlists/plex-99/sources/"+itoa(srcs[1].ID), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete source status = %d; body=%s", rec.Code, rec.Body.String())
	}
	updated, _ := db.GetPlaylistByID(sqlDB, pl.ID)
	if updated.Source != "plex" {
		t.Fatalf("source after deleting last constituent = %q, want plex", updated.Source)
	}
	if srcs, _ = db.GetPlaylistSources(sqlDB, pl.ID); len(srcs) != 0 {
		t.Fatalf("sources after deleting last constituent = %+v, want none", srcs)
	}
}

// runMerge merges tracked playlist "10" with "20" on a fake Plex and returns
// the outcome plus the playlists Plex was told to delete.
func runMerge(t *testing.T, sqlDB *sql.DB, user *db.User, refuseDelete string) (notifications.Notification, []string) {
	t.Helper()
	var mu sync.Mutex
	var deleted []string
	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/playlists/")
			if id == refuseDelete {
				http.Error(w, "busy", http.StatusInternalServerError)
				return
			}
			mu.Lock()
			deleted = append(deleted, id)
			mu.Unlock()
		case r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"99","title":"Both"}]}}`))
		case r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"client-1"}}`))
		default:
			writePlexTracks(w, []fakePlexTrack{{RatingKey: "t" + r.URL.Path, PlaylistItemID: 1, Title: "Song"}})
		}
	})
	if _, err := sqlDB.Exec("UPDATE user_servers SET server_url = ?", srv.URL); err != nil {
		t.Fatal(err)
	}
	h := newPlaylistsHandler(sqlDB)
	h.Queue = actionqueue.New(h.Notifications)
	router := testRouter(sqlDB, http.MethodPost, "/playlists/merge", h.merge)
	body := url.Values{"id": {"10", "20"}, "targetName": {"Both"}}.Encode()
	if rec := authedRequest(t, sqlDB, router, user, http.MethodPost, "/playlists/merge", body, "application/x-www-form-urlencoded"); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	n := waitForNotification(t, h.Notifications, user.ID)
	mu.Lock()
	defer mu.Unlock()
	return n, deleted
}

func seedSpotifyPlaylist(t *testing.T, sqlDB *sql.DB, user *db.User) *db.Playlist {
	t.Helper()
	seedUserServer(t, sqlDB, user.ID, "http://127.0.0.1:1")
	pl, err := db.CreatePlaylistRowForServer(sqlDB, user.ID, "client-1", "10", "Hits", "spotify", "https://open.spotify.com/playlist/1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateSchedule(sqlDB, user.ID, pl.ID, 0, "playlist_refresh", "daily", "2026-01-01", "{}"); err != nil {
		t.Fatal(err)
	}
	return pl
}

func TestMergeProtectsHandAddedTracksAndReportsSchedules(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedSpotifyPlaylist(t, sqlDB, user)

	n, deleted := runMerge(t, sqlDB, user, "")
	if n.Status != notifications.StatusSuccess || !strings.Contains(n.Detail, "1 refresh schedule") {
		t.Fatalf("notification = %+v", n)
	}
	if strings.Join(deleted, ",") != "10,20" {
		t.Fatalf("deleted = %v, want both originals", deleted)
	}
	merged, err := db.GetPlaylistByPlexIDForServer(sqlDB, user.ID, "client-1", "99")
	if err != nil || merged == nil {
		t.Fatalf("merged row = %v, %v", merged, err)
	}
	srcs, _ := db.GetPlaylistSources(sqlDB, merged.ID)
	if len(srcs) != 2 || srcs[0].Source != "spotify" || srcs[1].Source != db.SourceHandAdded {
		t.Fatalf("sources = %+v, want spotify plus the hand-added marker", srcs)
	}
}

func TestMergeKeepsRowOfPlaylistPlexRefusedToDelete(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	pl := seedSpotifyPlaylist(t, sqlDB, user)
	runMerge(t, sqlDB, user, "10")
	if kept, _ := db.GetPlaylistByID(sqlDB, pl.ID); kept == nil {
		t.Fatal("the original is still in Plex but its source link is gone")
	}
}

func TestMergeStopsBeforeDeletingWhenSourcesCannotBeRead(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedSpotifyPlaylist(t, sqlDB, user)
	if _, err := sqlDB.Exec("DROP TABLE playlist_sources"); err != nil {
		t.Fatal(err)
	}
	n, deleted := runMerge(t, sqlDB, user, "")
	if n.Status != notifications.StatusError || len(deleted) != 0 {
		t.Fatalf("status = %q, deleted = %v, want an error and nothing deleted", n.Status, deleted)
	}
}

func TestMergeFormExcludesSmartPlaylists(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[
			{"ratingKey":"1","title":"Normal","playlistType":"audio","smart":false,"leafCount":5},
			{"ratingKey":"2","title":"Dynamic","playlistType":"audio","smart":true,"leafCount":12},
			{"ratingKey":"3","title":"Movies","playlistType":"video","smart":false,"leafCount":3}
		]}}`))
	})
	seedUserServer(t, sqlDB, user.ID, srv.URL)
	h := newPlaylistsHandler(sqlDB)
	router := testRouter(sqlDB, http.MethodGet, "/playlists/merge", h.mergeForm)
	rec := authedRequest(t, sqlDB, router, user, http.MethodGet, "/playlists/merge", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Normal") || strings.Contains(body, "Dynamic") || strings.Contains(body, "Movies") {
		t.Fatalf("mergeForm must show only normal audio playlists; body=%s", body)
	}
}

func TestMergeAccumulateAndFilePlaylistsProtectTracksWithoutDuplicatingMarker(t *testing.T) {
	t.Run("accumulate schedule marks merged playlist hand-added", func(t *testing.T) {
		sqlDB := newTestDB(t)
		user := newTestUser(t, sqlDB)
		seedUserServer(t, sqlDB, user.ID, "http://127.0.0.1:1")
		p1, _ := db.CreatePlaylistRowForServer(sqlDB, user.ID, "client-1", "10", "Archive", "spotify", "https://open.spotify.com/playlist/1")
		_, _ = db.CreatePlaylistRowForServer(sqlDB, user.ID, "client-1", "20", "Chart", "deezer", "https://www.deezer.com/playlist/2")
		_, _ = db.CreateSchedule(sqlDB, user.ID, p1.ID, 0, "playlist_refresh", "daily", "2026-01-01", `{"updateMode":"accumulate"}`)

		n, _ := runMerge(t, sqlDB, user, "")
		if n.Status != notifications.StatusSuccess {
			t.Fatalf("notification = %+v", n)
		}
		merged, _ := db.GetPlaylistByPlexIDForServer(sqlDB, user.ID, "client-1", "99")
		srcs, _ := db.GetPlaylistSources(sqlDB, merged.ID)
		if len(srcs) != 3 || srcs[2].Source != db.SourceHandAdded {
			t.Fatalf("sources = %+v, want spotify, deezer, hand-added", srcs)
		}
	})

	t.Run("merging already-protected playlist with file playlist deduplicates hand-added", func(t *testing.T) {
		sqlDB := newTestDB(t)
		user := newTestUser(t, sqlDB)
		seedUserServer(t, sqlDB, user.ID, "http://127.0.0.1:1")
		p1, _ := db.CreatePlaylistRowForServer(sqlDB, user.ID, "client-1", "10", "AlreadyMerged", "merged", "")
		_ = db.ReplacePlaylistSources(sqlDB, p1.ID, []db.PlaylistSource{
			{Source: "spotify", SourceURL: "https://open.spotify.com/playlist/1", Name: "S1"},
			db.HandAddedSource(),
		})
		_, _ = db.CreatePlaylistRowForServer(sqlDB, user.ID, "client-1", "20", "FromFile", "file", "file-FromFile")

		n, _ := runMerge(t, sqlDB, user, "")
		if n.Status != notifications.StatusSuccess {
			t.Fatalf("notification = %+v", n)
		}
		merged, _ := db.GetPlaylistByPlexIDForServer(sqlDB, user.ID, "client-1", "99")
		srcs, _ := db.GetPlaylistSources(sqlDB, merged.ID)
		if len(srcs) != 2 || srcs[0].Source != "spotify" || srcs[1].Source != db.SourceHandAdded {
			t.Fatalf("sources = %+v, want exactly 1 spotify + 1 hand-added (deduplicated)", srcs)
		}
	})
}

func TestDeleteHandAddedMarkerRevertsToSingleLiveSource(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedUserServer(t, sqlDB, user.ID, "http://127.0.0.1:1")
	srv, _ := db.GetUserMusicServer(sqlDB, user.ID)
	pl, _ := db.CreatePlaylistRowForServer(sqlDB, user.ID, srv.ServerClientID, "plex-88", "Combo", "merged", "")
	_ = db.ReplacePlaylistSources(sqlDB, pl.ID, []db.PlaylistSource{
		{Source: "spotify", SourceURL: "https://open.spotify.com/playlist/abc", Name: "Spot"},
		db.HandAddedSource(),
	})
	srcs, _ := db.GetPlaylistSources(sqlDB, pl.ID)
	h := &PlaylistsHandler{DB: sqlDB, PlexAuth: &auth.PlexClient{ClientID: "cid"}, Tmpl: nopTemplates()}
	delRouter := testRouter(sqlDB, http.MethodDelete, "/playlists/{plexId}/sources/{sourceId}", h.deleteSource)

	rec := authedRequest(t, sqlDB, delRouter, user, http.MethodDelete, "/playlists/plex-88/sources/"+itoa(srcs[1].ID), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated, _ := db.GetPlaylistByID(sqlDB, pl.ID)
	if updated.Source != "spotify" || updated.SourceURL.String != "https://open.spotify.com/playlist/abc" {
		t.Fatalf("updated = %+v, want single spotify source", updated)
	}
	if rem, _ := db.GetPlaylistSources(sqlDB, pl.ID); len(rem) != 0 {
		t.Fatalf("remaining sources = %+v, want empty", rem)
	}
}
