package handlers

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	deemixsvc "github.com/drevilish/playlist-lab/internal/services/deemix"
	lidarrsvc "github.com/drevilish/playlist-lab/internal/services/lidarr"
)

// LidarrAPIHandler serves the machine-to-machine API used by Lidarr:
//   - POST   /api/lidarr/webhook               (Lidarr On Import / Test webhook)
//   - GET    /api/lidarr/deemix/status         (Deemix ARL/capabilities + folder settings)
//   - GET    /api/lidarr/deemix/albums/search  (Deezer album catalog search for indexer)
//   - GET    /api/lidarr/deemix/albums/recent  (Recent/chart albums for RSS sync & indexer test)
//   - POST   /api/lidarr/deemix/downloads      (Queue a Deezer album download at a given bitrate)
//   - GET    /api/lidarr/deemix/downloads      (List Lidarr-managed Deemix queue items)
//   - DELETE /api/lidarr/deemix/downloads      (Cancel or remove a Lidarr queue item by ?uuid=...)
type LidarrAPIHandler struct {
	Lidarr *lidarrsvc.Service
	Deemix *deemixsvc.Service
}

func RegisterLidarrAPI(r chi.Router, h *LidarrAPIHandler) {
	r.Route("/api/lidarr", func(r chi.Router) {
		r.Use(h.requireAPIKey)
		r.Post("/webhook", h.webhook)
		r.Get("/deemix/status", h.deemixStatus)
		r.Get("/deemix/albums/search", h.searchAlbums)
		r.Get("/deemix/albums/recent", h.recentAlbums)
		r.Post("/deemix/downloads", h.queueAlbumDownload)
		r.Get("/deemix/downloads", h.listDownloads)
		r.Delete("/deemix/downloads", h.removeDownload)
	})
}

func (h *LidarrAPIHandler) requireAPIKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.Lidarr == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Lidarr integration is not enabled"})
			return
		}
		expected := h.Lidarr.GetIntegrationKey()
		if expected == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Lidarr integration API key is not configured in Settings > Admin > Lidarr"})
			return
		}
		got := extractIntegrationKey(r)
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func extractIntegrationKey(r *http.Request) string {
	if k := strings.TrimSpace(r.Header.Get("X-Api-Key")); k != "" {
		return k
	}
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	if _, pass, ok := r.BasicAuth(); ok && strings.TrimSpace(pass) != "" {
		return strings.TrimSpace(pass)
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *LidarrAPIHandler) webhook(w http.ResponseWriter, r *http.Request) {
	var payload lidarrsvc.WebhookPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid webhook JSON"})
		return
	}
	event := strings.ToLower(strings.TrimSpace(payload.EventType))
	if event == "test" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "event": "test"})
		return
	}
	matched := h.Lidarr.HandleImportWebhook(payload)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"event":           payload.EventType,
		"matchedRequests": matched,
	})
}

func (h *LidarrAPIHandler) deemixStatus(w http.ResponseWriter, r *http.Request) {
	if h.Deemix == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Deemix service is not available"})
		return
	}
	writeJSON(w, http.StatusOK, h.Deemix.AccountStatus())
}

func (h *LidarrAPIHandler) searchAlbums(w http.ResponseWriter, r *http.Request) {
	if h.Deemix == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Deemix service is not available"})
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	albums, total, err := h.Deemix.SearchAlbumsCatalog(q, offset, limit)
	if err != nil {
		slog.Warn("Lidarr album search failed", "component", "lidarr_api", "query", q, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if albums == nil {
		albums = []deemixsvc.LidarrAlbumResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"albums": albums,
		"total":  total,
	})
}

func (h *LidarrAPIHandler) recentAlbums(w http.ResponseWriter, r *http.Request) {
	if h.Deemix == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Deemix service is not available"})
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	albums, total, err := h.Deemix.RecentAlbumsCatalog(limit)
	if err != nil {
		slog.Warn("Lidarr recent albums lookup failed", "component", "lidarr_api", "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if albums == nil {
		albums = []deemixsvc.LidarrAlbumResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"albums": albums,
		"total":  total,
	})
}

func (h *LidarrAPIHandler) queueAlbumDownload(w http.ResponseWriter, r *http.Request) {
	if h.Deemix == nil || h.Deemix.ARL() == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Deemix ARL is not configured in Playlist Lab"})
		return
	}
	var req struct {
		URL     string `json:"url"`
		AlbumID string `json:"albumId"`
		Bitrate string `json:"bitrate"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		target = strings.TrimSpace(req.AlbumID)
	}
	if target == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url or albumId is required"})
		return
	}

	queued, bitrate, err := h.Deemix.QueueAlbumForLidarr(target, req.Bitrate)
	if err != nil {
		status := http.StatusBadGateway
		msg := err.Error()
		if strings.HasPrefix(msg, "invalid deezer album") || strings.HasPrefix(msg, "unsupported bitrate") {
			status = http.StatusBadRequest
		}
		slog.Warn("Lidarr album download request failed", "component", "lidarr_api", "target", target, "error", err)
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}
	slog.Info("Queued Deemix album download for Lidarr", "component", "lidarr_api", "uuid", queued.UUID, "title", queued.Title, "artist", queued.Artist, "bitrate", bitrate)
	code := http.StatusAccepted
	if queued.AlreadyQueued {
		code = http.StatusOK
	}
	writeJSON(w, code, map[string]any{
		"uuid":          queued.UUID,
		"title":         queued.Title,
		"artist":        queued.Artist,
		"bitrate":       bitrate,
		"status":        "inQueue",
		"alreadyQueued": queued.AlreadyQueued,
	})
}

type lidarrQueueItemResponse struct {
	UUID       string `json:"uuid"`
	ID         string `json:"id"`
	Type       string `json:"type"`
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Bitrate    string `json:"bitrate"`
	Explicit   bool   `json:"explicit"`
	Status     string `json:"status"`
	Progress   int    `json:"progress"`
	Size       int    `json:"size"`
	Downloaded int    `json:"downloaded"`
	Failed     int    `json:"failed"`
	OutputPath string `json:"outputPath"`
	Error      string `json:"error,omitempty"`
}

func (h *LidarrAPIHandler) listDownloads(w http.ResponseWriter, r *http.Request) {
	if h.Deemix == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Deemix service is not available"})
		return
	}
	entries := h.Deemix.ListLidarrQueue()
	items := make([]lidarrQueueItemResponse, 0, len(entries))
	for _, e := range entries {
		items = append(items, lidarrQueueItemResponse{
			UUID:       e.UUID,
			ID:         e.Item.ItemID,
			Type:       e.Item.Type,
			Title:      e.Item.Title,
			Artist:     e.Item.Artist,
			Bitrate:    e.Item.Bitrate,
			Explicit:   e.Item.Explicit,
			Status:     e.Item.Status,
			Progress:   e.Item.Progress,
			Size:       e.Item.Size,
			Downloaded: e.Item.Downloaded,
			Failed:     e.Item.Failed,
			OutputPath: e.Item.OutputPath,
			Error:      e.Error,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *LidarrAPIHandler) removeDownload(w http.ResponseWriter, r *http.Request) {
	if h.Deemix == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Deemix service is not available"})
		return
	}
	uuid := strings.TrimSpace(r.URL.Query().Get("uuid"))
	if uuid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "uuid query parameter is required"})
		return
	}
	removed := h.Deemix.RemoveLidarrDownload(uuid)
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed})
}
