package handlers

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

func TestBackupExportAndRestoreValidation(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)

	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/playlists":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"pl-1","title":"Road Trip","playlistType":"audio","leafCount":1}]}}`))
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

	// Export produces valid backupFile JSON with the selected playlist's track.
	exportRouter := testRouter(sqlDB, http.MethodGet, "/backup/export", h.export)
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
