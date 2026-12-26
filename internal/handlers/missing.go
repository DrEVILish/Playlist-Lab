// Package handlers: missing.go is the "missing tracks" page: tracks that
// matched in the source but couldn't be
// found on Plex, offering to retry matching, manually rematch, seed a
// sonically-similar replacement, or hand them off to deemix/Lidarr for
// acquisition.
//
// Retrying a large batch does a real Plex search per track and can take
// well over a minute, so a retry runs detached from
// the request that started it; the client follows
// GET /missing/retry-status/stream to watch progress. Deemix/Lidarr downloads and "Deemix All" instead run
// through the shared actionqueue+notifications pattern every other
// background job in this app uses.
package handlers

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/pulse"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	deemixsvc "github.com/drevilish/playlist-lab/internal/services/deemix"
	lidarrsvc "github.com/drevilish/playlist-lab/internal/services/lidarr"
	"github.com/drevilish/playlist-lab/internal/services/matching"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

type MissingHandler struct {
	DB            *sql.DB
	PlexAuth      *auth.PlexClient
	Tmpl          *Templates
	Notifications *notifications.Store
	Queue         *actionqueue.Queue
	Deemix        *deemixsvc.Service
	Lidarr        *lidarrsvc.Service

	mu            sync.Mutex
	activeRetries map[int64]*retryProgress
	pending       map[int64]map[int64]db.MissingTrack
	retryChanged  pulse.Signal // fires on every change to activeRetries
}

// retryProgress is exported-field so html/template (used to render
// partials/missing_retry_status.html) can read it directly.
type retryProgress struct {
	Current, Total int
	Err            string
}

func RegisterMissing(r chi.Router, mw *auth.Middleware, h *MissingHandler) {
	h.activeRetries = map[int64]*retryProgress{}
	h.pending = map[int64]map[int64]db.MissingTrack{}

	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Get("/missing", h.page)
		r.Get("/missing/list", h.list)
		r.Get("/missing/export", h.exportCSV)
		r.Get("/missing/retry-status", h.retryStatus)
		r.Get("/missing/retry-status/stream", h.retryStream)
		r.Post("/missing/retry", h.retry)
		r.Post("/missing/deemix-all", h.deemixAll)
		r.Post("/missing/{id}/deemix-download", h.deemixDownload)
		r.Post("/missing/{id}/lidarr-download", h.lidarrDownload)
		r.Post("/missing/{id}/rematch", h.rematch)
		r.Get("/missing/{id}/match", h.openMatchModal)
		r.Get("/missing/{id}/match-search", h.matchSearch)
		r.Post("/missing/{id}/replace-similar", h.replaceSimilar)
		r.Delete("/missing/{id}", h.deleteTrack)
		r.Delete("/missing/playlist/{playlistId}", h.clearPlaylist)
		r.Post("/missing/bulk-remove", h.bulkRemove)
	})
}

func (h *MissingHandler) matchingSettings(userID int64) matching.Settings {
	raw := logging.Value(db.GetMatchingSettingsJSON(h.DB, userID))
	return matching.SettingsFromJSON(raw)
}

type missingGroup struct {
	PlaylistID   int64
	PlaylistName string
	Source       string
	Tracks       []db.MissingTrack
}

func groupMissingTracks(dbConn *sql.DB, tracks []db.MissingTrack) []missingGroup {
	order := []int64{}
	byPlaylist := map[int64]*missingGroup{}
	for _, t := range tracks {
		g, ok := byPlaylist[t.PlaylistID]
		if !ok {
			name := "Unknown"
			if p, _ := db.GetPlaylistByID(dbConn, t.PlaylistID); p != nil {
				name = p.Name
			}
			g = &missingGroup{PlaylistID: t.PlaylistID, PlaylistName: name, Source: t.Source}
			byPlaylist[t.PlaylistID] = g
			order = append(order, t.PlaylistID)
		}
		g.Tracks = append(g.Tracks, t)
	}
	out := make([]missingGroup, 0, len(order))
	for _, id := range order {
		out = append(out, *byPlaylist[id])
	}
	return out
}

// page renders GET /missing - the list itself loads via hx-trigger="load"
// against GET /missing/list, matching cross_import.html's pattern.
func (h *MissingHandler) page(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	h.Tmpl.RenderPage(w, r, "missing", map[string]any{"User": user, "DeemixReady": h.deemixReady()})
}

// deemixReady / lidarrReady: download actions are only offered once the
// service is set up (Settings > Deemix / Lidarr), rather than failing on
// click.
func (h *MissingHandler) deemixReady() bool { return h.Deemix != nil && h.Deemix.ARL() != "" }

func (h *MissingHandler) lidarrReady() bool {
	if h.Lidarr == nil {
		return false
	}
	c := h.Lidarr.GetConfig()
	return c.URL != "" && c.APIKey != ""
}

// list renders GET /missing/list: every missing track grouped by playlist,
// or (with ?playlistId=) just that one playlist's, for the Playlists table's
// inline expando row.
func (h *MissingHandler) list(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	var playlistID int64
	if raw := r.URL.Query().Get("playlistId"); raw != "" {
		playlistID, _ = strconv.ParseInt(raw, 10, 64)
	}
	h.renderGroups(w, user.ID, playlistID)
}

// exportCSV is GET /missing/export - same stdlib encoding/csv approach and
// column-per-visible-field shape as PlaylistsHandler.exportCSV
// (playlists.go), one row per missing track grouped by
// playlist the same way the page itself groups them.
func (h *MissingHandler) exportCSV(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	tracks, err := db.GetUserMissingTracks(h.DB, user.ID)
	if err != nil {
		httpError(w, r, err, "Failed to load missing tracks", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", `attachment; filename="missing-tracks.csv"`)
	cw := csv.NewWriter(w)
	cw.Write([]string{"Playlist", "Title", "Artist", "Album", "Source", "Added"})
	for _, group := range groupMissingTracks(h.DB, tracks) {
		for _, t := range group.Tracks {
			cw.Write([]string{
				group.PlaylistName, t.Title, t.Artist, t.Album.String, t.Source, dateFromUnix(t.AddedAt),
			})
		}
	}
	cw.Flush()
}

func (h *MissingHandler) retryProgress(userID int64) *retryProgress {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.activeRetries[userID]; p != nil {
		cp := *p
		return &cp
	}
	return nil
}

func (h *MissingHandler) renderRetryStatus(w http.ResponseWriter, userID int64) {
	h.Tmpl.RenderPartial(w, "partials/missing_retry_status.html", map[string]any{"Progress": h.retryProgress(userID)})
}

// retryStream pushes a running retry's progress until it ends.
func (h *MissingHandler) retryStream(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	changes, unsubscribe := h.retryChanged.Subscribe()
	defer unsubscribe()
	streamFragment(w, r, changes, func(w http.ResponseWriter) bool {
		p := h.retryProgress(user.ID)
		h.Tmpl.RenderPartial(w, "missing_retry_line", p)
		return p == nil || p.Err != ""
	})
}

func (h *MissingHandler) retryStatus(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	h.renderRetryStatus(w, user.ID)
}

// retry is POST /api/missing/retry: retries either one playlist's
// tracks, a specific set, or everything, in the background.
func (h *MissingHandler) retry(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	logging.Check(r.ParseForm())

	all, err := db.GetUserMissingTracks(h.DB, user.ID)
	if err != nil {
		httpError(w, r, err, "internal error", http.StatusInternalServerError)
		return
	}
	var toRetry []db.MissingTrack
	// "id" (repeated) backs the Missing Tracks page's bulk-select "Retry
	// Selected" - hx-include gathers every checked
	// row-select checkbox onto this same request rather than needing a
	// separate bulk-specific route.
	ids := r.Form["missingId"]
	if len(ids) == 0 {
		ids = r.Form["id"]
	}
	if len(ids) > 0 {
		wanted := make(map[int64]bool, len(ids))
		for _, raw := range ids {
			if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
				wanted[id] = true
			}
		}
		for _, t := range all {
			if wanted[t.ID] {
				toRetry = append(toRetry, t)
			}
		}
	} else if tid := r.FormValue("trackId"); tid != "" {
		id, _ := strconv.ParseInt(tid, 10, 64)
		for _, t := range all {
			if t.ID == id {
				toRetry = append(toRetry, t)
			}
		}
	} else if pid := r.FormValue("playlistId"); pid != "" {
		id, _ := strconv.ParseInt(pid, 10, 64)
		for _, t := range all {
			if t.PlaylistID == id {
				toRetry = append(toRetry, t)
			}
		}
	} else {
		toRetry = all
	}

	if len(toRetry) == 0 {
		h.renderRetryStatus(w, user.ID)
		return
	}

	userServer, err := db.GetUserMusicServer(h.DB, user.ID)
	if err != nil || userServer == nil {
		httpError(w, r, err, "No server selected. Please select a server first.", http.StatusBadRequest)
		return
	}

	h.mu.Lock()
	existing := h.activeRetries[user.ID]
	if existing != nil && existing.Err != "" {
		delete(h.activeRetries, user.ID)
		h.retryChanged.Notify()
		existing = nil
	}
	if existing != nil {
		queue := h.pending[user.ID]
		if queue == nil {
			queue = map[int64]db.MissingTrack{}
			h.pending[user.ID] = queue
		}
		for _, t := range toRetry {
			queue[t.ID] = t
		}
		h.mu.Unlock()
		h.renderRetryStatus(w, user.ID)
		return
	}
	// Reserve activeRetries[user.ID] here, synchronously, rather than
	// leaving it to be set inside the goroutine below: startRetryChain only
	// acquires h.mu and sets it after the goroutine actually gets scheduled,
	// so a second retry() call (a double-click, or two tabs) landing in
	// that gap used to see existing == nil too and spawn its own chain over
	// the same tracks. Reserving it here, still under the same lock as the
	// check above, closes that window.
	h.activeRetries[user.ID] = &retryProgress{Total: len(toRetry)}
	h.retryChanged.Notify()
	h.mu.Unlock()

	goRecover("missing-track retry", func() {
		h.startRetryChain(user.ID, user, userServer, toRetry)
	})
	h.renderRetryStatus(w, user.ID)
}

func (h *MissingHandler) retryBatchTitle(tracks []db.MissingTrack) string {
	seen := map[int64]bool{}
	var ids []int64
	for _, t := range tracks {
		if !seen[t.PlaylistID] {
			seen[t.PlaylistID] = true
			ids = append(ids, t.PlaylistID)
		}
	}
	if len(ids) > 1 {
		return fmt.Sprintf("Matching %d playlists", len(ids))
	}
	if len(ids) == 1 {
		if p, _ := db.GetPlaylistByID(h.DB, ids[0]); p != nil {
			return "Matching: " + p.Name
		}
	}
	return "Matching missing tracks"
}

// startRetryChain runs one retry batch, then - if more tracks were queued
// while it ran - immediately runs another for those. Meant to run in its
// own goroutine.
func (h *MissingHandler) startRetryChain(userID int64, user *db.User, userServer *db.UserServer, tracks []db.MissingTrack) {
	if len(tracks) == 0 {
		return
	}
	h.mu.Lock()
	h.activeRetries[userID] = &retryProgress{Total: len(tracks)}
	h.retryChanged.Notify()
	h.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Missing-track retry chain panicked", "panic", r, "userId", userID, "stack", string(debug.Stack()))
			h.mu.Lock()
			delete(h.activeRetries, userID)
			h.retryChanged.Notify()
			delete(h.pending, userID)
			h.mu.Unlock()
			panic(r)
		}
	}()

	notification := h.Notifications.Add(userID, notifications.TypeRetryMatch, h.retryBatchTitle(tracks), fmt.Sprintf("0 of %d", len(tracks)), notifications.StatusInProgress, nil)

	totalAttempted, totalMatched := 0, 0
	batch := tracks
	for len(batch) > 0 {
		totalAttempted += len(batch)
		matched, err := h.runRetryBatch(userID, user, userServer, batch, notification.ID)
		if err != nil {
			slog.Error("Missing-track retry chain failed", "error", err, "userId", userID)
			h.mu.Lock()
			var next retryProgress
			if existing := h.activeRetries[userID]; existing != nil {
				next = *existing
			} else {
				next.Total = len(tracks)
			}
			next.Err = err.Error()
			h.activeRetries[userID] = &next
			h.retryChanged.Notify()
			delete(h.pending, userID)
			h.mu.Unlock()
			status, detail := notifications.StatusError, err.Error()
			h.Notifications.Update(userID, notification.ID, notifications.Patch{Status: &status, Detail: &detail})
			return
		}
		totalMatched += matched

		// Drain pending under lock; only delete activeRetries when pending is
		// empty under the same lock so enqueueRetry never strands a batch.
		batch = nil
		for {
			h.mu.Lock()
			queue := h.pending[userID]
			delete(h.pending, userID)
			if len(queue) == 0 {
				delete(h.activeRetries, userID)
				h.retryChanged.Notify()
				h.mu.Unlock()
				break
			}
			h.mu.Unlock()

			stillMissing := logging.Value(db.GetUserMissingTracks(h.DB, userID))
			stillMissingIDs := map[int64]bool{}
			for _, t := range stillMissing {
				stillMissingIDs[t.ID] = true
			}
			for _, t := range queue {
				if stillMissingIDs[t.ID] {
					batch = append(batch, t)
				}
			}
			if len(batch) > 0 {
				h.mu.Lock()
				h.activeRetries[userID] = &retryProgress{Total: len(batch)}
				h.retryChanged.Notify()
				h.mu.Unlock()
				// The notification keeps the first batch's title; it is not
				// renamed (via Patch.Title) to the follow-up batch's playlist.
				break
			}
		}
	}

	status := notifications.StatusSuccess
	detail := fmt.Sprintf("Matched %d of %d", totalMatched, totalAttempted)
	progressPct := 100
	h.Notifications.Update(userID, notification.ID, notifications.Patch{Status: &status, Progress: &progressPct, Detail: &detail})
}

// runRetryBatch matches and re-adds one batch of missing tracks.
func (h *MissingHandler) runRetryBatch(userID int64, user *db.User, userServer *db.UserServer, tracks []db.MissingTrack, notificationID string) (int, error) {
	sourceTracks := make([]matching.Track, len(tracks))
	for i, t := range tracks {
		sourceTracks[i] = matching.Track{Title: t.Title, Artist: t.Artist, Album: t.Album.String}
	}

	manualMatches := logging.Value(db.GetUserManualMatches(h.DB, userID))
	remembered := make([]matching.RememberedMatch, len(manualMatches))
	for i, m := range manualMatches {
		remembered[i] = matching.RememberedMatch{Title: m.Title, Artist: m.Artist, Album: m.Album.String, PlexRatingKey: m.PlexRatingKey}
	}
	rememberedMap := matching.BuildRememberedMatchMap(remembered)

	client := plexClient(h.PlexAuth.ClientID, user, userServer)
	progress := func(current, total int) {
		h.mu.Lock()
		h.activeRetries[userID] = &retryProgress{Current: current, Total: total}
		h.retryChanged.Notify()
		h.mu.Unlock()
		detail := fmt.Sprintf("%d of %d", current, total)
		pct := 0
		if total > 0 {
			pct = current * 100 / total
		}
		h.Notifications.Update(userID, notificationID, notifications.Patch{Progress: &pct, Detail: &detail})
	}

	settings := h.matchingSettings(userID)
	matched, err := matching.MatchPlaylist(sourceTracks, client, userServer.LibraryID.String, settings, progress, nil, rememberedMap)
	if err != nil {
		return 0, err
	}
	matching.RememberMatches(h.DB, userID, matched)

	target := matching.PlaylistTarget{ServerClientID: userServer.ServerClientID, LibraryID: userServer.LibraryID.String}
	matchedCount := 0
	for i, m := range matched {
		if m.Matched && m.PlexRatingKey != "" {
			if matching.InsertMatchedTrackIntoPlaylist(h.DB, client, target, tracks[i], m.PlexRatingKey) {
				matchedCount++
			}
		}
	}
	return matchedCount, nil
}

// deemixDownload is POST /:id/deemix-download: search deemix for this
// track and queue the top match for download.
func (h *MissingHandler) deemixDownload(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	trackID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid track id", http.StatusBadRequest)
		return
	}
	track, ok := h.findMissingTrack(user.ID, trackID)
	if !ok {
		http.Error(w, "missing track not found", http.StatusNotFound)
		return
	}

	userServer := logging.Value(db.GetUserMusicServer(h.DB, user.ID))
	settings := h.matchingSettings(user.ID)

	h.Queue.Enqueue(user.ID, "Deemix: "+track.Title, notifications.TypeDeemix, func(notificationID string) error {
		result, err := h.queueDeemixForTrack(user.ID, user, userServer, track, settings)
		if err != nil {
			return fmt.Errorf("failed to queue deemix download: %w", err)
		}
		if result == nil {
			return fmt.Errorf("no deemix match found for %q - %q", track.Artist, track.Title)
		}
		detail := fmt.Sprintf("Queued %s · %d%% match", result.Artist, int(result.Score+0.5))
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Detail: &detail})
		return nil
	})
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusOK)
}

type deemixQueueResult struct {
	Title, Artist string
	Score         float64
}

// queueDeemixForTrack searches deemix for one missing track and queues its
// best match, if there is one good enough - shared by the single-track
// route and the "Deemix All" batch.
func (h *MissingHandler) queueDeemixForTrack(userID int64, user *db.User, userServer *db.UserServer, track db.MissingTrack, settings matching.Settings) (*deemixQueueResult, error) {
	firstArtist := firstArtistName(track.Artist)
	matches, err := h.Deemix.FindBestMatches(track.Title, firstArtist, settings, 1)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, nil
	}
	best := matches[0]

	downloadURL := h.Deemix.ResolveDownloadURL(best.Match)
	isFullAlbum := downloadURL != best.Match.Link
	queued, err := h.Deemix.QueueDownload(downloadURL, best.Match.Link)
	if err != nil {
		return nil, err
	}

	detail := best.Match.Artist.Name
	if isFullAlbum {
		detail += " · full album"
	}
	detail += fmt.Sprintf(" · %d%% match", int(best.Score+0.5))

	var reconcile *matching.ReconcileTarget
	if user != nil && userServer != nil {
		reconcile = &matching.ReconcileTarget{
			MissingTrackID: track.ID, ServerURL: userServer.ServerURL,
			PlexToken: plex.ResolveToken(user.PlexToken, userServer.AccessToken.String),
			LibraryID: userServer.LibraryID.String, ServerClientID: userServer.ServerClientID,
		}
	}
	h.Deemix.StartDownload(deemixsvc.DownloadRequest{
		UserID: userID, Title: track.Title, Detail: detail, UUID: queued.UUID,
		AlreadyQueued: queued.AlreadyQueued, Reconcile: reconcile,
	})

	slog.Info("Queued deemix download for missing track", "userId", userID, "trackId", track.ID, "score", best.Score, "alreadyQueued", queued.AlreadyQueued)
	return &deemixQueueResult{Title: best.Match.Title, Artist: best.Match.Artist.Name, Score: best.Score}, nil
}

func firstArtistName(artist string) string {
	for _, sep := range []string{",", "&", "/"} {
		if idx := strings.Index(artist, sep); idx != -1 {
			artist = artist[:idx]
		}
	}
	return strings.TrimSpace(artist)
}

// deemixAll is POST /deemix-all: retry matching against Plex, then queue
// every still-missing track (of one playlist, or the whole library) for
// download, through the shared action queue.
func (h *MissingHandler) deemixAll(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	if err := r.ParseForm(); err != nil {
		httpError(w, r, err, "invalid form", http.StatusBadRequest)
		return
	}
	var playlistID int64
	title := "Deemix All"
	if pid := r.FormValue("playlistId"); pid != "" {
		id, err := strconv.ParseInt(pid, 10, 64)
		if err != nil || id <= 0 {
			http.Error(w, "invalid playlist ID", http.StatusBadRequest)
			return
		}
		playlist, err := db.GetPlaylistByID(h.DB, id)
		if err != nil {
			slog.Error("Deemix All: could not load playlist", "error", err)
			http.Error(w, "could not load playlist", http.StatusInternalServerError)
			return
		}
		if playlist == nil || playlist.UserID != user.ID {
			http.Error(w, "playlist not found", http.StatusNotFound)
			return
		}
		playlistID, title = id, "Deemix All: "+playlist.Name
	}

	userServer, err := db.GetUserMusicServer(h.DB, user.ID)
	if err != nil || userServer == nil {
		httpError(w, r, err, "No server selected. Please select a server first.", http.StatusBadRequest)
		return
	}
	settings := h.matchingSettings(user.ID)

	h.Queue.Enqueue(user.ID, title, notifications.TypeDeemix, func(notificationID string) error {
		stillMissing, err := h.missingForPlaylist(user.ID, playlistID)
		if err != nil {
			return fmt.Errorf("loading missing tracks: %w", err)
		}
		if len(stillMissing) > 0 {
			h.mu.Lock()
			retryBusy := h.activeRetries[user.ID] != nil && h.activeRetries[user.ID].Err == ""
			if !retryBusy {
				h.activeRetries[user.ID] = &retryProgress{Total: len(stillMissing)}
				h.retryChanged.Notify()
			}
			h.mu.Unlock()
			if retryBusy {
				return fmt.Errorf("a Plex retry is already running; wait for it to finish before running Deemix All")
			}
			{
				detail := fmt.Sprintf("Matching %d track(s) against Plex first...", len(stillMissing))
				h.Notifications.Update(user.ID, notificationID, notifications.Patch{Detail: &detail})
				h.startRetryChain(user.ID, user, userServer, stillMissing)
				h.mu.Lock()
				var retryErr string
				if prog := h.activeRetries[user.ID]; prog != nil {
					retryErr = prog.Err
				}
				h.mu.Unlock()
				if retryErr != "" {
					return fmt.Errorf("Plex pre-check failed (%s); skipping downloads", retryErr)
				}
				stillMissing, err = h.missingForPlaylist(user.ID, playlistID)
				if err != nil {
					return fmt.Errorf("reloading missing tracks: %w", err)
				}
			}
		}

		if len(stillMissing) == 0 {
			status, detail, pct := notifications.StatusSuccess, "Everything matched in Plex - nothing left to download", 100
			h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Progress: &pct, Detail: &detail})
			return nil
		}

		queued, unmatched, failed := 0, 0, 0
		for i, track := range stillMissing {
			pct := i * 100 / len(stillMissing)
			detail := fmt.Sprintf("Searching deemix - %d of %d", i+1, len(stillMissing))
			h.Notifications.Update(user.ID, notificationID, notifications.Patch{Progress: &pct, Detail: &detail})

			result, err := h.queueDeemixForTrack(user.ID, user, userServer, track, settings)
			switch {
			case err != nil:
				failed++
				slog.Warn("Deemix All: failed to queue a track", "error", err, "userId", user.ID, "trackId", track.ID)
			case result == nil:
				unmatched++
			default:
				queued++
			}
		}

		parts := []string{fmt.Sprintf("Queued %d of %d", queued, len(stillMissing))}
		if unmatched > 0 {
			parts = append(parts, fmt.Sprintf("%d with no good enough match", unmatched))
		}
		if failed > 0 {
			parts = append(parts, fmt.Sprintf("%d failed", failed))
		}
		status := notifications.StatusSuccess
		if failed > 0 {
			status = notifications.StatusError
		}
		detail := strings.Join(parts, " · ")
		pct := 100
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Progress: &pct, Detail: &detail})
		return nil
	})

	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusOK)
}

func (h *MissingHandler) missingForPlaylist(userID, playlistID int64) ([]db.MissingTrack, error) {
	all, err := db.GetUserMissingTracks(h.DB, userID)
	if err != nil || playlistID == 0 {
		return all, err
	}
	var out []db.MissingTrack
	for _, track := range all {
		if track.PlaylistID == playlistID {
			out = append(out, track)
		}
	}
	return out, nil
}

// goRecover runs fn in a new goroutine with panic recovery, logging via
// slog instead of taking down the whole process - for background work
// that intentionally runs outside actionqueue (whose own worker already
// recovers panics for everything it dispatches) but still shouldn't be
// able to crash every other user's request over one bad response or nil
// dereference.
var backgroundWG sync.WaitGroup

// WaitBackground blocks until all goroutines started via goRecover finish,
// or until ctx expires. Called during graceful shutdown before sqlDB.Close().
func WaitBackground(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		backgroundWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func goRecover(name string, fn func()) {
	backgroundWG.Add(1)
	go func() {
		defer backgroundWG.Done()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("background goroutine panicked", "component", "handlers", "name", name, "panic", r, "stack", string(debug.Stack()))
			}
		}()
		fn()
	}()
}

// lidarrDownload is POST /:id/lidarr-download.
func (h *MissingHandler) lidarrDownload(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	trackID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid track id", http.StatusBadRequest)
		return
	}
	track, ok := h.findMissingTrack(user.ID, trackID)
	if !ok {
		http.Error(w, "missing track not found", http.StatusNotFound)
		return
	}

	userServer := logging.Value(db.GetUserMusicServer(h.DB, user.ID))
	firstArtist := firstArtistName(track.Artist)

	h.Queue.Enqueue(user.ID, "Lidarr: "+track.Title, notifications.TypeLidarr, func(notificationID string) error {
		artistLookup, err := h.Lidarr.FindArtist(firstArtist)
		if err != nil {
			return err
		}
		if artistLookup == nil {
			return fmt.Errorf("no Lidarr match found for artist %q", firstArtist)
		}
		artistID, err := h.Lidarr.AddAndMonitorArtist(*artistLookup)
		if err != nil {
			return err
		}
		album := logging.Value(h.Lidarr.FindAlbumForArtist(artistID, track.Album.String))
		var albumID int
		if album != nil {
			albumID = album.ID
		}
		commandID, err := h.Lidarr.TriggerSearch(artistID, albumID)
		if err != nil {
			return err
		}

		detail := artistLookup.ArtistName + " · full discography"
		if album != nil {
			detail = artistLookup.ArtistName + " · " + album.Title
		}
		searchNotif := h.Notifications.Add(user.ID, notifications.TypeLidarr, track.Title, detail, notifications.StatusInProgress, nil)

		if userServer != nil {
			albumTitle := track.Album.String
			if album != nil && album.Title != "" {
				albumTitle = album.Title
			}
			goRecover("Lidarr.TrackSearch", func() {
				h.Lidarr.TrackSearch(lidarrsvc.TrackRequest{
					UserID:         user.ID,
					NotificationID: searchNotif.ID,
					CommandID:      commandID,
					ArtistID:       artistID,
					AlbumID:        albumID,
					ArtistName:     artistLookup.ArtistName,
					AlbumTitle:     albumTitle,
					TrackTitle:     track.Title,
					Reconcile: matching.ReconcileTarget{
						MissingTrackID: trackID, ServerURL: userServer.ServerURL,
						PlexToken: plex.ResolveToken(user.PlexToken, userServer.AccessToken.String),
						LibraryID: userServer.LibraryID.String, ServerClientID: userServer.ServerClientID,
					},
				})
			})
		} else {
			status, errDetail := notifications.StatusError, "No Plex server configured to reconcile against"
			h.Notifications.Update(user.ID, searchNotif.ID, notifications.Patch{Status: &status, Detail: &errDetail})
		}
		slog.Info("Triggered Lidarr search for missing track", "userId", user.ID, "trackId", trackID, "artistId", artistID, "commandId", commandID)
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Detail: &detail})
		return nil
	})
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusOK)
}

func (h *MissingHandler) findMissingTrack(userID, trackID int64) (db.MissingTrack, bool) {
	all, err := db.GetUserMissingTracks(h.DB, userID)
	if err != nil {
		logging.Check(err)
		return db.MissingTrack{}, false
	}
	for _, t := range all {
		if t.ID == trackID {
			return t, true
		}
	}
	return db.MissingTrack{}, false
}

// rematch is POST /:id/rematch: manually rematch a missing track to a
// specific Plex track by ratingKey.
func (h *MissingHandler) rematch(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	trackID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid track id", http.StatusBadRequest)
		return
	}
	logging.Check(r.ParseForm())
	ratingKey := r.FormValue("ratingKey")
	if ratingKey == "" {
		http.Error(w, "ratingKey is required", http.StatusBadRequest)
		return
	}
	track, ok := h.findMissingTrack(user.ID, trackID)
	if !ok {
		http.Error(w, "missing track not found", http.StatusNotFound)
		return
	}
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil {
		httpError(w, r, err, "No server selected", http.StatusBadRequest)
		return
	}

	target := matching.PlaylistTarget{ServerClientID: userServer.ServerClientID, LibraryID: userServer.LibraryID.String}
	if !matching.InsertMatchedTrackIntoPlaylist(h.DB, client, target, track, ratingKey) {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Rematch track", track.Artist+" - "+track.Title, notifications.StatusError, nil)
		http.Error(w, "Failed to add track to playlist", http.StatusInternalServerError)
		return
	}
	logging.Check(db.RecordManualMatch(h.DB, user.ID, track.Title, track.Artist, track.Album.String, ratingKey))
	slog.Info("Missing track manually rematched", "userId", user.ID, "trackId", trackID, "ratingKey", ratingKey)
	h.Notifications.Add(user.ID, notifications.TypeAction, "Rematch track", track.Artist+" - "+track.Title, notifications.StatusSuccess, nil)

	h.renderGroups(w, user.ID, scopeParam(r))
}

// replaceSimilar is POST /:id/replace-similar: seeds off one of the
// artist's other tracks already in the library and uses Plex's own
// sonic-analysis "nearest" results to pick a stand-in.
func (h *MissingHandler) replaceSimilar(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	trackID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid track id", http.StatusBadRequest)
		return
	}
	track, ok := h.findMissingTrack(user.ID, trackID)
	if !ok {
		http.Error(w, "missing track not found", http.StatusNotFound)
		return
	}
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || userServer.LibraryID.String == "" {
		httpError(w, r, err, "No server selected", http.StatusBadRequest)
		return
	}

	artist, err := client.SearchArtist(userServer.LibraryID.String, track.Artist)
	if err != nil || artist == nil || artist.RatingKey == "" {
		msg := fmt.Sprintf("No artist matching %q found in your Plex library", track.Artist)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Find similar track", msg, notifications.StatusError, nil)
		httpError(w, r, err, msg, http.StatusNotFound)
		return
	}
	seedTracks, err := client.GetArtistPopularTracks(userServer.LibraryID.String, artist.RatingKey, 1)
	if err != nil || len(seedTracks) == 0 {
		msg := fmt.Sprintf("%q has no tracks in your Plex library to seed a similarity search from", track.Artist)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Find similar track", msg, notifications.StatusError, nil)
		httpError(w, r, err, msg, http.StatusNotFound)
		return
	}
	candidates, err := client.GetSonicallySimilarTracks(seedTracks[0].RatingKey, userServer.LibraryID.String, plex.SonicSimilarOptions{MaxDistance: 0.25, Limit: 10})
	if err != nil {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Find similar track", err.Error(), notifications.StatusError, nil)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	existingKeys := map[string]bool{}
	if playlist, _ := db.GetPlaylistByID(h.DB, track.PlaylistID); playlist != nil && !strings.HasPrefix(playlist.PlexPlaylistID, "pending-") {
		if playlistTracks, err := client.GetPlaylistTracks(playlist.PlexPlaylistID); err == nil {
			for _, t := range playlistTracks {
				existingKeys[t.RatingKey] = true
			}
		}
	}
	var replacement *plex.Track
	for i := range candidates {
		if candidates[i].RatingKey != "" && !existingKeys[candidates[i].RatingKey] {
			replacement = &candidates[i]
			break
		}
	}
	if replacement == nil {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Find similar track", "No sonically similar replacement found for "+track.Artist+" - "+track.Title, notifications.StatusError, nil)
		http.Error(w, "No sonically similar replacement found for this track", http.StatusNotFound)
		return
	}

	target := matching.PlaylistTarget{ServerClientID: userServer.ServerClientID, LibraryID: userServer.LibraryID.String}
	if !matching.InsertMatchedTrackIntoPlaylist(h.DB, client, target, track, replacement.RatingKey) {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Find similar track", "Found a similar track but failed to add it to the playlist", notifications.StatusError, nil)
		http.Error(w, "Found a similar track but failed to add it to the playlist", http.StatusInternalServerError)
		return
	}
	slog.Info("Replaced missing track with sonically similar match", "userId", user.ID, "trackId", trackID,
		"original", track.Artist+" - "+track.Title, "replacement", replacement.GrandparentTitle+" - "+replacement.Title)
	h.Notifications.Add(user.ID, notifications.TypeAction, "Find similar track",
		fmt.Sprintf("Replaced with %s - %s", replacement.GrandparentTitle, replacement.Title), notifications.StatusSuccess, nil)

	h.renderGroups(w, user.ID, scopeParam(r))
}

// renderGroups renders every missing track grouped by playlist, or (with
// playlistID != 0) just that one playlist's, for the inline expando row.
func (h *MissingHandler) renderGroups(w http.ResponseWriter, userID, playlistID int64) {
	tracks := logging.Value(db.GetUserMissingTracks(h.DB, userID))
	if playlistID != 0 {
		filtered := make([]db.MissingTrack, 0, len(tracks))
		for _, t := range tracks {
			if t.PlaylistID == playlistID {
				filtered = append(filtered, t)
			}
		}
		tracks = filtered
	}
	h.Tmpl.RenderPartial(w, "partials/missing_list.html", map[string]any{
		"Groups": groupMissingTracks(h.DB, tracks), "TotalCount": len(tracks), "Scope": playlistID,
		"DeemixReady": h.deemixReady(), "LidarrReady": h.lidarrReady(),
	})
}

// scopeParam reads the listScope query param that the Playlists table's
// inline expando adds to every action URL in partials/missing_list.html, so
// the response stays scoped to that one playlist instead of replacing the
// whole (differently-targeted) /missing page's list. Absent on the full
// /missing page, which keeps its original unscoped behavior.
func scopeParam(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.URL.Query().Get("listScope"), 10, 64)
	return id
}

// deleteTrack is DELETE /:id.
func (h *MissingHandler) deleteTrack(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	trackID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid track id", http.StatusBadRequest)
		return
	}
	if _, ok := h.findMissingTrack(user.ID, trackID); !ok {
		http.Error(w, "missing track not found", http.StatusNotFound)
		return
	}
	if err := db.RemoveMissingTrack(h.DB, trackID); err != nil {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Dismiss missing track", err.Error(), notifications.StatusError, nil)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.renderGroups(w, user.ID, scopeParam(r))
}

// bulkRemove is the Missing Tracks page's bulk-select "Remove Selected"
// - the same per-track removal deleteTrack already
// does, just looped over every checked row-select checkbox instead of one
// id from the URL path.
func (h *MissingHandler) bulkRemove(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	logging.Check(r.ParseForm())
	ids := r.Form["missingId"]
	if len(ids) == 0 {
		ids = r.Form["id"]
	}
	all, err := db.GetUserMissingTracks(h.DB, user.ID)
	if err != nil {
		httpError(w, r, err, "internal error", http.StatusInternalServerError)
		return
	}
	owned := make(map[int64]bool, len(all))
	for _, t := range all {
		owned[t.ID] = true
	}
	failed := 0
	for _, raw := range ids {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			continue
		}
		if !owned[id] {
			continue
		}
		if err := db.RemoveMissingTrack(h.DB, id); err != nil {
			slog.Warn("bulk-remove: failed to remove missing track", "error", err, "trackId", id)
			failed++
		}
	}
	if failed > 0 {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Dismiss missing tracks", fmt.Sprintf("%d of %d failed", failed, len(ids)), notifications.StatusError, nil)
	} else {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Dismiss missing tracks", fmt.Sprintf("Dismissed %d", len(ids)), notifications.StatusSuccess, nil)
	}
	h.renderGroups(w, user.ID, scopeParam(r))
}

// clearPlaylist is DELETE /playlist/:playlistId.
func (h *MissingHandler) clearPlaylist(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	playlistID, err := strconv.ParseInt(chi.URLParam(r, "playlistId"), 10, 64)
	if err != nil {
		http.Error(w, "invalid playlist id", http.StatusBadRequest)
		return
	}
	playlist, err := db.GetPlaylistByID(h.DB, playlistID)
	if err != nil || playlist == nil {
		httpError(w, r, err, "playlist not found", http.StatusNotFound)
		return
	}
	if playlist.UserID != user.ID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := db.ClearPlaylistMissingTracks(h.DB, playlistID); err != nil {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Clear missing tracks", err.Error(), notifications.StatusError, nil)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.Notifications.Add(user.ID, notifications.TypeAction, "Clear missing tracks", playlist.Name, notifications.StatusSuccess, nil)
	h.renderGroups(w, user.ID, scopeParam(r))
}
