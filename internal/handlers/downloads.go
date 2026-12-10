package handlers

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/deemix"
	"github.com/drevilish/playlist-lab/internal/services/matching"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

// DownloadsHandler serves the manual Deemix download page (/downloads):
// search Deezer tracks/albums, paste a Deezer track or album URL, queue
// downloads, and watch the live download queue.
type DownloadsHandler struct {
	DB            *sql.DB
	PlexAuth      *auth.PlexClient
	Tmpl          *Templates
	Notifications *notifications.Store
	Deemix        *deemix.Service
}

func RegisterDownloads(r chi.Router, mw *auth.Middleware, h *DownloadsHandler) {
	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Get("/downloads", h.page)
		r.Get("/downloads/search", h.search)
		r.Post("/downloads/queue", h.queue)
		r.Get("/downloads/queue", h.queueFragment)
		r.Post("/downloads/queue/cancel", h.cancel)
		r.Post("/downloads/queue/clear", h.clearCompleted)
	})
}

func (h *DownloadsHandler) deemixReady() bool {
	return h.Deemix != nil && h.Deemix.ARL() != ""
}

func (h *DownloadsHandler) page(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	isAdmin, _ := db.IsAdmin(h.DB, user.ID)
	var bitrateLabel string
	if h.Deemix != nil {
		switch h.Deemix.Settings().MaxBitrate {
		case deemix.BitrateFLAC:
			bitrateLabel = "FLAC"
		case deemix.BitrateMP3_128:
			bitrateLabel = "MP3 128"
		default:
			bitrateLabel = "MP3 320"
		}
	}
	h.Tmpl.RenderPage(w, r, "downloads", map[string]any{
		"DeemixReady":  h.deemixReady(),
		"IsAdmin":      isAdmin,
		"BitrateLabel": bitrateLabel,
	})
}

func (h *DownloadsHandler) search(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	kind := r.URL.Query().Get("type")
	if kind != "album" {
		kind = "track"
	}
	if query == "" {
		h.Tmpl.RenderPartial(w, "partials/downloads_results.html", map[string]any{
			"Query": "",
			"Kind":  kind,
		})
		return
	}
	if h.Deemix == nil {
		h.Tmpl.RenderPartial(w, "partials/downloads_results.html", map[string]any{
			"Query": query,
			"Kind":  kind,
			"Error": "Deemix service is not configured.",
		})
		return
	}

	data := map[string]any{
		"Query":       query,
		"Kind":        kind,
		"DeemixReady": h.deemixReady(),
	}
	if kind == "album" {
		albums, err := h.Deemix.SearchAlbum(query)
		if err != nil {
			slog.Warn("manual download album search failed", "component", "downloads", "query", query, "error", err)
			data["Error"] = "Could not search Deezer right now. Try again."
		} else {
			data["Albums"] = albums
		}
	} else {
		tracks, err := h.Deemix.SearchTrack(query)
		if err != nil {
			slog.Warn("manual download track search failed", "component", "downloads", "query", query, "error", err)
			data["Error"] = "Could not search Deezer right now. Try again."
		} else {
			data["Tracks"] = tracks
		}
	}
	h.Tmpl.RenderPartial(w, "partials/downloads_results.html", data)
}

func (h *DownloadsHandler) queue(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	if !h.deemixReady() {
		h.renderQueue(w, "", "Deemix is not configured yet. Add a Deezer ARL in Settings > Admin > Deemix.")
		return
	}
	_ = r.ParseForm()
	rawURL := strings.TrimSpace(r.FormValue("url"))
	if rawURL == "" {
		h.renderQueue(w, "", "Paste a Deezer track or album URL to download.")
		return
	}
	fallbackURL := strings.TrimSpace(r.FormValue("fallbackUrl"))

	queued, err := h.Deemix.QueueDownload(rawURL, fallbackURL)
	if err != nil {
		slog.Warn("manual download queue failed", "component", "downloads", "userId", user.ID, "url", rawURL, "error", err)
		h.renderQueue(w, "", err.Error())
		return
	}

	var reconcile *matching.ReconcileTarget
	if _, srv, _ := musicClient(h.DB, h.PlexAuth.ClientID, user); srv != nil && srv.LibraryID.Valid {
		reconcile = &matching.ReconcileTarget{
			ServerURL:      srv.ServerURL,
			ServerClientID: srv.ServerClientID,
			LibraryID:      srv.LibraryID.String,
			PlexToken:      plex.ResolveToken(user.PlexToken, srv.AccessToken.String),
		}
	}

	title := queued.Title
	if queued.Artist != "" {
		title = fmt.Sprintf("%s — %s", queued.Artist, queued.Title)
	}
	if title == "" {
		title = "Deemix download"
	}
	detail := "Queued for download"
	if queued.AlreadyQueued {
		detail = "Already in queue"
	}

	h.Deemix.StartDownload(deemix.DownloadRequest{
		UserID:        user.ID,
		Title:         title,
		Detail:        detail,
		UUID:          queued.UUID,
		AlreadyQueued: queued.AlreadyQueued,
		Reconcile:     reconcile,
	})
	h.renderQueue(w, fmt.Sprintf("Queued: %s", title), "")
}

func (h *DownloadsHandler) queueFragment(w http.ResponseWriter, r *http.Request) {
	h.renderQueue(w, "", "")
}

func (h *DownloadsHandler) cancel(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	uuid := strings.TrimSpace(r.FormValue("uuid"))
	if uuid == "" || h.Deemix == nil {
		h.renderQueue(w, "", "Download not found in queue.")
		return
	}
	if h.Deemix.CancelDownload(uuid) {
		h.renderQueue(w, "Download cancelled.", "")
		return
	}
	h.renderQueue(w, "", "")
}

func (h *DownloadsHandler) clearCompleted(w http.ResponseWriter, r *http.Request) {
	if h.Deemix == nil {
		h.renderQueue(w, "", "")
		return
	}
	n := h.Deemix.ClearCompletedQueue()
	if n > 0 {
		h.renderQueue(w, fmt.Sprintf("Cleared %d finished item(s).", n), "")
		return
	}
	h.renderQueue(w, "", "")
}

func (h *DownloadsHandler) renderQueue(w http.ResponseWriter, notice, errMsg string) {
	var items []deemix.QueueEntry
	hasActive, hasFinished := false, false
	if h.Deemix != nil {
		items = h.Deemix.ListQueue()
		for _, it := range items {
			if it.Active {
				hasActive = true
			} else {
				hasFinished = true
			}
		}
	}
	h.Tmpl.RenderPartial(w, "partials/downloads_queue.html", map[string]any{
		"Items":       items,
		"HasActive":   hasActive,
		"HasFinished": hasFinished,
		"Notice":      notice,
		"Error":       errMsg,
	})
}
