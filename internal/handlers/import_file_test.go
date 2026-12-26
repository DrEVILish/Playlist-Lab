package handlers

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

func TestFileImport_RejectsDisallowedExtensionAndCrossUserConfirm(t *testing.T) {
	sqlDB := newTestDB(t)
	alice, _ := db.CreateUser(sqlDB, "u-alice", "alice", "tok-a", "")
	bob, _ := db.CreateUser(sqlDB, "u-bob", "bob", "tok-b", "")
	seedUserServer(t, sqlDB, alice.ID, "http://127.0.0.1:1")
	seedUserServer(t, sqlDB, bob.ID, "http://127.0.0.1:1")

	pending := newPendingFileStore()
	h := &ImportHandler{
		DB:            sqlDB,
		PlexAuth:      auth.NewPlexClient("cid", "Playlist Lab"),
		Tmpl:          nopTemplates(),
		Notifications: notifications.NewStore(),
		PendingFiles:  pending,
	}

	// Disallowed file extension is rejected cleanly.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "payload.exe")
	_, _ = part.Write([]byte("Artist - Song"))
	_ = mw.Close()

	previewRouter := testRouter(sqlDB, http.MethodPost, "/import/file/preview", h.previewFileImport)
	rec := authedRequest(t, sqlDB, previewRouter, alice, http.MethodPost, "/import/file/preview", body.String(), mw.FormDataContentType())
	if !strings.Contains(rec.Body.String(), "Unsupported file type") {
		t.Fatalf("expected unsupported extension error, got status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Oversized file (>100KB) is rejected.
	var big bytes.Buffer
	mw2 := multipart.NewWriter(&big)
	part2, _ := mw2.CreateFormFile("file", "huge.txt")
	_, _ = part2.Write(bytes.Repeat([]byte("a"), maxFileImportPreviewSize+512))
	_ = mw2.Close()
	rec = authedRequest(t, sqlDB, previewRouter, alice, http.MethodPost, "/import/file/preview", big.String(), mw2.FormDataContentType())
	if !strings.Contains(rec.Body.String(), "too large") {
		t.Fatalf("expected size-limit error, got status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Bob cannot confirm Alice's pending file import session.
	sid := pending.New(alice.ID, "mix.txt", "Alice Mix", []adapters.TrackInfo{{Title: "Song", Artist: "Artist"}})
	confirmRouter := testRouter(sqlDB, http.MethodPost, "/import/file/confirm/{sessionId}", h.confirmFileImport)
	rec = authedRequest(t, sqlDB, confirmRouter, bob, http.MethodPost, "/import/file/confirm/"+sid, "", "application/x-www-form-urlencoded")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user confirm status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	if _, ok := pending.Get(sid, alice.ID); !ok {
		t.Fatal("failed cross-user confirm must not consume Alice's pending file")
	}
}

func TestCollectionsDelete_RejectsCrossUserIDOR(t *testing.T) {
	sqlDB := newTestDB(t)
	alice, _ := db.CreateUser(sqlDB, "u-alice", "alice", "tok-a", "")
	bob, _ := db.CreateUser(sqlDB, "u-bob", "bob", "tok-b", "")
	srvA, err := db.AddUserServer(sqlDB, alice.ID, "SrvA", "cid-a", "http://127.0.0.1:1", "1", "Movies", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddUserServer(sqlDB, bob.ID, "SrvB", "cid-b", "http://127.0.0.1:1", "1", "Movies", "", true); err != nil {
		t.Fatal(err)
	}
	coll, err := db.CreateCollection(sqlDB, alice.ID, srvA.ID, "1", "movie", "Alice Coll", "", "manual", "[]", "[]", "sync")
	if err != nil {
		t.Fatal(err)
	}

	h := &CollectionsHandler{DB: sqlDB, PlexAuth: auth.NewPlexClient("cid", "Playlist Lab"), Tmpl: nopTemplates(), Notifications: notifications.NewStore()}
	router := testRouter(sqlDB, http.MethodDelete, "/collections/{id}", h.delete)
	rec := authedRequest(t, sqlDB, router, bob, http.MethodDelete, "/collections/"+itoa(coll.ID), "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user collection delete status = %d, want 404", rec.Code)
	}
	stillThere, err := db.GetCollectionByID(sqlDB, coll.ID)
	if err != nil || stillThere == nil {
		t.Fatalf("Alice's collection was deleted by Bob: %v", err)
	}
}

func TestPlaylistsShare_RejectsDisabledAndDifferentServerTargets(t *testing.T) {
	sqlDB := newTestDB(t)
	alice, _ := db.CreateUser(sqlDB, "u-alice", "alice", "tok-a", "")
	bob, _ := db.CreateUser(sqlDB, "u-bob", "bob", "tok-b", "")
	if _, err := db.AddUserServer(sqlDB, alice.ID, "SrvA", "cid-a", "http://127.0.0.1:1", "1", "Music", "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddUserServer(sqlDB, bob.ID, "SrvB", "cid-b", "http://127.0.0.1:1", "1", "Music", "", true); err != nil {
		t.Fatal(err)
	}

	h := &PlaylistsHandler{DB: sqlDB, PlexAuth: auth.NewPlexClient("cid", "Playlist Lab"), Tmpl: nopTemplates(), Notifications: notifications.NewStore()}
	router := testRouter(sqlDB, http.MethodPost, "/playlists/{plexId}/share", h.share)

	// Different Plex server rejected.
	form := url.Values{"targetUserId": {itoa(bob.ID)}}.Encode()
	rec := authedRequest(t, sqlDB, router, alice, http.MethodPost, "/playlists/pl-1/share", form, "application/x-www-form-urlencoded")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "different Plex server") {
		t.Fatalf("cross-server share: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Disabled target user rejected.
	if err := db.DisableUser(sqlDB, bob.ID); err != nil {
		t.Fatal(err)
	}
	rec = authedRequest(t, sqlDB, router, alice, http.MethodPost, "/playlists/pl-1/share", form, "application/x-www-form-urlencoded")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "target user not found") {
		t.Fatalf("disabled-user share: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
