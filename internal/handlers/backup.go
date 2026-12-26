// Package handlers: backup.go serves playlist backup and restore. Backup is
// a plain GET download (browser handles the "save file" part natively -
// no client-side Blob/anchor-click dance needed). Restore reuses the same
// pieces as import.go's file-upload path: importsvc.ImportTracksFromFile to
// match each backed-up playlist's tracks against the user's Plex library,
// then importsvc.FinalizeImportResult to create it - restore never
// overwrites a same-named playlist, since FinalizeImportResult always
// creates fresh.
package handlers

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	"github.com/drevilish/playlist-lab/internal/services/importsvc"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

type BackupHandler struct {
	DB            *sql.DB
	PlexAuth      *auth.PlexClient
	Tmpl          *Templates
	Notifications *notifications.Store
	Queue         *actionqueue.Queue
}

func RegisterBackup(r chi.Router, mw *auth.Middleware, h *BackupHandler) {
	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Get("/backup", h.page)
		r.Get("/backup/export", h.export)
		r.Post("/backup/restore", h.restore)
	})
}

func (h *BackupHandler) page(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	userServer := logging.Value(db.GetUserMusicServer(h.DB, user.ID))
	data := map[string]any{"User": user, "HasServer": userServer != nil && userServer.LibraryID.Valid}
	if userServer != nil && userServer.LibraryID.Valid {
		client := plexClient(h.PlexAuth.ClientID, user, userServer)
		if playlists, err := client.GetPlaylists(); err == nil {
			audio := make([]plex.Playlist, 0, len(playlists))
			for _, p := range playlists {
				if p.PlaylistType == "audio" {
					audio = append(audio, p)
				}
			}
			data["Playlists"] = audio
		}
	}
	if IsModalRequest(r) {
		h.Tmpl.RenderModal(w, r, "backup_restore", "Backup and restore", data)
		return
	}
	h.Tmpl.RenderPage(w, r, "backup_restore", data)
}

// backupTrack/backupPlaylist/backupFile keep the backup JSON shape fixed,
// so a file exported by an earlier version of the app can still be
// restored here.
type backupTrack struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Album  string `json:"album,omitempty"`
}

type backupPlaylist struct {
	Title      string        `json:"title"`
	Tracks     []backupTrack `json:"tracks"`
	BackupDate string        `json:"backupDate"`
}

type backupFile struct {
	Version    int              `json:"version"`
	ExportDate string           `json:"exportDate"`
	ServerName string           `json:"serverName"`
	Playlists  []backupPlaylist `json:"playlists"`
}

// export downloads a backup: the selected Plex playlist IDs (repeated
// "id" form values on a GET, since this is a plain browser download link,
// not a fetch) get their tracks pulled and written out as one JSON file.
func (h *BackupHandler) export(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	userServer, err := db.GetUserMusicServer(h.DB, user.ID)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		httpError(w, r, err, "no Plex server selected", http.StatusBadRequest)
		return
	}
	client := plexClient(h.PlexAuth.ClientID, user, userServer)

	ids := r.URL.Query()["id"]
	if len(ids) == 0 {
		http.Error(w, "no playlists selected", http.StatusBadRequest)
		return
	}
	plexPlaylists, err := client.GetPlaylists()
	if err != nil {
		httpError(w, r, err, "failed to load playlists from Plex", http.StatusBadGateway)
		return
	}
	byID := make(map[string]plex.Playlist, len(plexPlaylists))
	for _, p := range plexPlaylists {
		if p.PlaylistType == "audio" {
			byID[p.RatingKey] = p
		}
	}

	now := time.Now().Format(time.RFC3339)
	out := backupFile{Version: 1, ExportDate: now, ServerName: "Plex Server"}
	for _, id := range ids {
		p, ok := byID[id]
		if !ok {
			http.Error(w, "A selected playlist is no longer available", http.StatusNotFound)
			return
		}
		tracks, err := client.GetPlaylistTracks(id)
		if err != nil {
			slog.Warn("[Backup] failed to load playlist tracks", "playlistId", id, "error", err)
			http.Error(w, "Could not read all selected playlists from Plex", http.StatusBadGateway)
			return
		}
		bp := backupPlaylist{Title: p.Title, BackupDate: now}
		for _, t := range tracks {
			artist := t.DisplayArtist()
			if artist == "" {
				artist = "Unknown"
			}
			bp.Tracks = append(bp.Tracks, backupTrack{Title: t.Title, Artist: artist, Album: t.ParentTitle})
		}
		out.Playlists = append(out.Playlists, bp)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=plex-playlists-backup-%s.json", time.Now().Format("2006-01-02")))
	_ = json.NewEncoder(w).Encode(out)
}

// restore parses the uploaded backup JSON, then queues every playlist in it
// through the same match+create pipeline as a regular file import
// (importsvc.ImportTracksFromFile / FinalizeImportResult), so closing the page
// can't stop it half way. The outcome is reported in the notification.
func (h *BackupHandler) restore(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	userServer, err := db.GetUserMusicServer(h.DB, user.ID)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		httpError(w, r, err, "no Plex server selected", http.StatusBadRequest)
		return
	}

	if err := parseLimitedMultipart(w, r, maxImportFileSize); err != nil {
		httpError(w, r, err, "invalid or too-large file upload (50MB limit)", http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		httpError(w, r, err, "no backup file uploaded", http.StatusBadRequest)
		return
	}
	defer file.Close()
	if header.Size > maxImportFileSize {
		http.Error(w, "backup exceeds 50MB", http.StatusRequestEntityTooLarge)
		return
	}

	var data backupFile
	if err := json.NewDecoder(file).Decode(&data); err != nil || data.Version != 1 {
		httpError(w, r, err, "invalid backup file format", http.StatusBadRequest)
		return
	}
	if len(data.Playlists) == 0 {
		http.Error(w, "backup file contains no playlists", http.StatusBadRequest)
		return
	}

	client := plexClient(h.PlexAuth.ClientID, user, userServer)

	h.Queue.Enqueue(user.ID, "Restore backup", notifications.TypeAction, func(notificationID string) error {
		var failures []string
		for i, p := range data.Playlists {
			progress, detail := i*100/len(data.Playlists), fmt.Sprintf("Restoring %q (%d of %d)", p.Title, i+1, len(data.Playlists))
			h.Notifications.Update(user.ID, notificationID, notifications.Patch{Progress: &progress, Detail: &detail})
			if err := h.restorePlaylist(client, user.ID, userServer, p); err != nil {
				slog.Warn("[Backup] failed to restore playlist", "playlist", p.Title, "error", err)
				failures = append(failures, fmt.Sprintf("%s (%v)", p.Title, err))
			}
		}
		restored := len(data.Playlists) - len(failures)
		if len(failures) > 0 {
			return fmt.Errorf("restored %d of %d playlist(s). Failed: %s", restored, len(data.Playlists), strings.Join(failures, "; "))
		}
		status, progress, detail := notifications.StatusSuccess, 100, fmt.Sprintf("Restored %d playlist(s)", restored)
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &detail})
		return nil
	})

	w.WriteHeader(http.StatusAccepted)
	fmt.Fprintf(w, `<p class="text-muted">Restoring %d playlist(s) in the background. You can close this page - the result appears in your notifications.</p>`, len(data.Playlists))
}

func (h *BackupHandler) restorePlaylist(client *plex.Client, userID int64, userServer *db.UserServer, p backupPlaylist) error {
	tracks := make([]adapters.TrackInfo, len(p.Tracks))
	for i, t := range p.Tracks {
		tracks[i] = adapters.TrackInfo{Title: t.Title, Artist: t.Artist, Album: t.Album}
	}
	result, err := importsvc.ImportTracksFromFile(h.DB, client, p.Title, tracks, importsvc.Options{
		UserID: userID, LibraryID: userServer.LibraryID.String,
	}, nil, nil)
	if err != nil {
		return err
	}
	_, _, err = importsvc.FinalizeImportResult(h.DB, client, "backup-restore", "backup-"+p.Title, userID,
		userServer.ServerClientID, userServer.LibraryID.String, result, importsvc.FinalizeOpts{PlaylistName: p.Title})
	return err
}
