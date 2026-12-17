package handlers

import (
	"net/http"
	"net/url"
	"strings"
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
	if len(srcs) != 1 || srcs[0].Source != "spotify" {
		t.Fatalf("sources = %+v, want 1 spotify source", srcs)
	}

	// Deleting the last source reverts playlist.Source back to "plex" (not stuck as "merged").
	rec = authedRequest(t, sqlDB, delRouter, user, http.MethodDelete, "/playlists/plex-99/sources/"+itoa(srcs[0].ID), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete source status = %d; body=%s", rec.Code, rec.Body.String())
	}
	updated, _ := db.GetPlaylistByID(sqlDB, pl.ID)
	if updated.Source != "plex" {
		t.Fatalf("source after deleting last constituent = %q, want plex", updated.Source)
	}
}
