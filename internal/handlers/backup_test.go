package handlers

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

func TestBackupExportAndRestoreValidation(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)

	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/playlists":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"pl-1","title":"Road Trip","playlistType":"audio","leafCount":1},{"ratingKey":"vid-1","title":"Movies","playlistType":"video","leafCount":3}]}}`))
		case "/playlists/pl-1/items":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"tr-1","title":"Paranoid Android","grandparentTitle":"Radiohead","parentTitle":"OK Computer"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
		}
	})
	seedUserServer(t, sqlDB, user.ID, srv.URL)

	h := &BackupHandler{
		DB:            sqlDB,
		PlexAuth:      &auth.PlexClient{ClientID: "cid"},
		Tmpl:          nopTemplates(),
		Notifications: notifications.NewStore(),
	}

	// Backup page omits non-audio playlists.
	pageRouter := testRouter(sqlDB, http.MethodGet, "/backup", h.page)
	pageRec := authedRequest(t, sqlDB, pageRouter, user, http.MethodGet, "/backup", "", "")
	if pageRec.Code != http.StatusOK || !strings.Contains(pageRec.Body.String(), "Road Trip") || strings.Contains(pageRec.Body.String(), "Movies") {
		t.Fatalf("backup page should show audio playlists only: status=%d", pageRec.Code)
	}

	// Export rejects video playlists and succeeds for audio playlists.
	exportRouter := testRouter(sqlDB, http.MethodGet, "/backup/export", h.export)
	vidRec := authedRequest(t, sqlDB, exportRouter, user, http.MethodGet, "/backup/export?id=vid-1", "", "")
	if vidRec.Code != http.StatusNotFound {
		t.Fatalf("export video playlist status = %d, want 404", vidRec.Code)
	}
	rec := authedRequest(t, sqlDB, exportRouter, user, http.MethodGet, "/backup/export?id=pl-1", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var bf backupFile
	if err := json.Unmarshal(rec.Body.Bytes(), &bf); err != nil {
		t.Fatalf("invalid backup JSON: %v", err)
	}
	if len(bf.Playlists) != 1 || bf.Playlists[0].Title != "Road Trip" || len(bf.Playlists[0].Tracks) != 1 {
		t.Fatalf("unexpected backupFile: %+v", bf)
	}

	// Restore rejects malformed JSON cleanly without panicking.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "bad.json")
	_, _ = part.Write([]byte("{not valid json"))
	_ = mw.Close()

	restoreRouter := testRouter(sqlDB, http.MethodPost, "/backup/restore", h.restore)
	rec = authedRequest(t, sqlDB, restoreRouter, user, http.MethodPost, "/backup/restore", body.String(), mw.FormDataContentType())
	if rec.Code != http.StatusBadRequest && !strings.Contains(strings.ToLower(rec.Body.String()), "invalid") {
		t.Fatalf("restore invalid JSON: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRestoreFinishesAfterThePageIsClosed(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	release := make(chan struct{})
	const hit = `{"ratingKey":"tr-1","title":"Creep","grandparentTitle":"Radiohead","parentTitle":"Pablo Honey","type":"track"}`
	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"new","title":"Good"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` + hit + `],"Hub":[{"type":"track","Metadata":[` + hit + `]}]}}`))
	})
	seedUserServer(t, sqlDB, user.ID, srv.URL)
	store := notifications.NewStore()
	h := &BackupHandler{DB: sqlDB, PlexAuth: &auth.PlexClient{ClientID: "cid"}, Tmpl: nopTemplates(), Notifications: store, Queue: actionqueue.New(store)}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "backup.json")
	_, _ = part.Write([]byte(`{"version":1,"playlists":[{"title":"Good","tracks":[{"title":"Creep","artist":"Radiohead"}]},{"title":"Bad","tracks":[{"title":"Zzz","artist":"Nobody"}]}]}`))
	_ = mw.Close()
	router := testRouter(sqlDB, http.MethodPost, "/backup/restore", h.restore)
	rec := authedRequest(t, sqlDB, router, user, http.MethodPost, "/backup/restore", body.String(), mw.FormDataContentType())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	// The response is out before any Plex work happened.
	close(release)
	n := waitForNotification(t, store, user.ID)
	if n.Status != notifications.StatusError || !strings.Contains(n.Detail, "1 of 2") || !strings.Contains(n.Detail, "Bad") {
		t.Fatalf("notification = %+v, want 1 of 2 restored and the failure named", n)
	}
}

func TestRestoreSuccessAndEmptyBackupRejection(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	const hit = `{"ratingKey":"tr-1","title":"Creep","grandparentTitle":"Radiohead","parentTitle":"Pablo Honey","type":"track"}`
	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"new-ok","title":"Good"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` + hit + `],"Hub":[{"type":"track","Metadata":[` + hit + `]}]}}`))
	})
	seedUserServer(t, sqlDB, user.ID, srv.URL)
	store := notifications.NewStore()
	h := &BackupHandler{DB: sqlDB, PlexAuth: &auth.PlexClient{ClientID: "cid"}, Tmpl: nopTemplates(), Notifications: store, Queue: actionqueue.New(store)}
	router := testRouter(sqlDB, http.MethodPost, "/backup/restore", h.restore)

	// Empty playlists array rejected with 400 (no background no-op queued).
	var emptyBody bytes.Buffer
	mw := multipart.NewWriter(&emptyBody)
	part, _ := mw.CreateFormFile("file", "empty.json")
	_, _ = part.Write([]byte(`{"version":1,"playlists":[]}`))
	_ = mw.Close()
	rec := authedRequest(t, sqlDB, router, user, http.MethodPost, "/backup/restore", emptyBody.String(), mw.FormDataContentType())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty backup status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	// Non-multipart upload reports updated 50MB limit message.
	rec = authedRequest(t, sqlDB, router, user, http.MethodPost, "/backup/restore", "plain", "text/plain")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "50MB") {
		t.Fatalf("bad upload status=%d body=%s, want 50MB limit text", rec.Code, rec.Body.String())
	}

	// All-good backup produces StatusSuccess notification.
	var okBody bytes.Buffer
	mw = multipart.NewWriter(&okBody)
	part, _ = mw.CreateFormFile("file", "good.json")
	_, _ = part.Write([]byte(`{"version":1,"playlists":[{"title":"Good","tracks":[{"title":"Creep","artist":"Radiohead"}]}]}`))
	_ = mw.Close()
	rec = authedRequest(t, sqlDB, router, user, http.MethodPost, "/backup/restore", okBody.String(), mw.FormDataContentType())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("good backup status = %d; body=%s", rec.Code, rec.Body.String())
	}
	n := waitForNotification(t, store, user.ID)
	if n.Status != notifications.StatusSuccess || !strings.Contains(n.Detail, "Restored 1 playlist(s)") {
		t.Fatalf("notification = %+v, want StatusSuccess for 1 playlist", n)
	}
}
