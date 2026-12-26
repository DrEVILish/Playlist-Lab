package handlers

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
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
		r.Get("/search", h.page)
		r.Get("/downloads/search", h.search)
		r.Get("/downloads/artist/{id}", h.artistReleases)
		r.Post("/downloads/queue", h.queue)
		r.Get("/downloads/queue", h.queueFragment)
		r.Get("/downloads/queue/stream", h.queueStream)
		r.Post("/downloads/queue/cancel", h.cancel)
		r.Post("/downloads/queue/clear", h.clearCompleted)
	})
}

func (h *DownloadsHandler) deemixReady() bool {
	return h.Deemix != nil && h.Deemix.ARL() != ""
}

func (h *DownloadsHandler) page(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	isAdmin := logging.Value(db.IsAdmin(h.DB, user.ID))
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
		"InitialQuery": strings.TrimSpace(r.URL.Query().Get("q")),
	})
}

type unifiedSearchRow struct {
	Kind        string // "Track", "Album", "Playlist", "Artist"
	Title       string
	Subtitle    string
	CoverURL    string
	Meta        string
	DownloadURL string
	ImportURL   string
	ArtistID    int
	score       int
}

// scoreUnifiedSearchRow ranks a Deezer result against the user's query so the
// best matches (exact/prefix title or artist+title hits, plus Deezer's own
// popularity/relevance rank) always appear at the top of the integrated table.
func scoreUnifiedSearchRow(query string, row unifiedSearchRow, deezerPos int) int {
	q := strings.ToLower(strings.TrimSpace(query))
	title := strings.ToLower(strings.TrimSpace(row.Title))
	sub := strings.ToLower(strings.TrimSpace(row.Subtitle))
	combined := title + " " + sub

	score := 0
	if q != "" {
		switch {
		case title == q:
			score += 100
		case strings.HasPrefix(title, q):
			score += 65
		case strings.Contains(title, q):
			score += 45
		}

		// Reward matching every query token across title + artist/subtitle
		// (e.g. "queen bohemian rhapsody" or "daft punk discovery").
		words := strings.Fields(q)
		if len(words) > 0 {
			matched := 0
			for _, w := range words {
				if strings.Contains(combined, w) {
					matched++
				}
			}
			if matched == len(words) {
				score += 40
			} else {
				score += (matched * 25) / len(words)
			}
		}
	}

	// Preserve Deezer's own popularity/relevance ordering within each type.
	if deezerPos < 10 {
		score += (10 - deezerPos) * 3
	}

	// Slight tie-breaker: direct catalog items (Track/Album/Artist) beat
	// user-made playlists when text match and rank are equal.
	switch row.Kind {
	case "Track":
		score += 8
	case "Album":
		score += 6
	case "Artist":
		score += 5
	case "Playlist":
		score += 1
	}
	return score
}

func rankUnifiedSearchRows(query string, rows []unifiedSearchRow) []unifiedSearchRow {
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].score > rows[j].score
	})
	if len(rows) > 25 {
		rows = rows[:25]
	}
	return rows
}

func isURLQuery(q string) bool {
	lower := strings.ToLower(q)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func isDeezerMediaURL(q string) bool {
	lower := strings.ToLower(q)
	return strings.Contains(lower, "deezer.com/") && (strings.Contains(lower, "/track/") || strings.Contains(lower, "/album/"))
}

func (h *DownloadsHandler) search(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		h.Tmpl.RenderPartial(w, "partials/downloads_results.html", map[string]any{
			"Query": "",
		})
		return
	}

	data := map[string]any{
		"Query":       query,
		"DeemixReady": h.deemixReady(),
	}

	// Direct URL pasted in the unified search bar: offer 1-click download for
	// Deezer track/album URLs, or playlist import/review for any playlist link.
	if isURLQuery(query) {
		data["IsURL"] = true
		data["IsDeezerMediaURL"] = isDeezerMediaURL(query)
		h.Tmpl.RenderPartial(w, "partials/downloads_results.html", data)
		return
	}

	if h.Deemix == nil {
		data["Error"] = "Deemix service is not configured."
		h.Tmpl.RenderPartial(w, "partials/downloads_results.html", data)
		return
	}

	var (
		tracks    []deemix.SearchResult
		albums    []deemix.AlbumSearchResult
		playlists []deemix.PlaylistSearchResult
		artists   []deemix.ArtistSearchResult
		trackErr  error
		albumErr  error
		plErr     error
		artErr    error
		wg        sync.WaitGroup
	)
	wg.Add(4)
	go func() { defer wg.Done(); tracks, trackErr = h.Deemix.SearchTrack(query) }()
	go func() { defer wg.Done(); albums, albumErr = h.Deemix.SearchAlbum(query) }()
	go func() { defer wg.Done(); playlists, plErr = h.Deemix.SearchPlaylist(query) }()
	go func() { defer wg.Done(); artists, artErr = h.Deemix.SearchArtist(query) }()
	wg.Wait()

	if trackErr != nil && albumErr != nil && plErr != nil && artErr != nil {
		slog.Warn("unified deezer search failed", "component", "downloads", "query", query, "error", trackErr)
		data["Error"] = "Could not search Deezer right now. Try again."
		h.Tmpl.RenderPartial(w, "partials/downloads_results.html", data)
		return
	}

	var rows []unifiedSearchRow
	for i, a := range artists {
		meta := ""
		if a.NbAlbum > 0 {
			meta = fmt.Sprintf("%d albums", a.NbAlbum)
		}
		row := unifiedSearchRow{
			Kind:     "Artist",
			Title:    a.Name,
			Subtitle: "Deezer artist",
			CoverURL: a.PictureSmall,
			Meta:     meta,
			ArtistID: a.ID,
		}
		row.score = scoreUnifiedSearchRow(query, row, i)
		rows = append(rows, row)
	}
	for i, t := range tracks {
		sub := t.Artist.Name
		if t.Album.Title != "" {
			sub += " · " + t.Album.Title
		}
		meta := ""
		if t.Duration > 0 {
			meta = fmt.Sprintf("%d:%02d", t.Duration/60, t.Duration%60)
		}
		row := unifiedSearchRow{
			Kind:        "Track",
			Title:       t.Title,
			Subtitle:    sub,
			CoverURL:    t.Album.CoverSmall,
			Meta:        meta,
			DownloadURL: fmt.Sprintf("https://www.deezer.com/track/%d", t.ID),
		}
		row.score = scoreUnifiedSearchRow(query, row, i)
		rows = append(rows, row)
	}
	for i, al := range albums {
		meta := fmt.Sprintf("%d tracks", al.NbTracks)
		if al.NbTracks == 1 {
			meta = "1 track"
		}
		sub := al.Artist.Name
		if al.RecordType != "" {
			sub += " · " + al.RecordType
		}
		row := unifiedSearchRow{
			Kind:        "Album",
			Title:       al.Title,
			Subtitle:    sub,
			CoverURL:    al.CoverSmall,
			Meta:        meta,
			DownloadURL: fmt.Sprintf("https://www.deezer.com/album/%d", al.ID),
		}
		row.score = scoreUnifiedSearchRow(query, row, i)
		rows = append(rows, row)
	}
	for i, p := range playlists {
		meta := fmt.Sprintf("%d tracks", p.NbTracks)
		sub := "Deezer playlist"
		if p.User.Name != "" {
			sub = "By " + p.User.Name
		}
		row := unifiedSearchRow{
			Kind:      "Playlist",
			Title:     p.Title,
			Subtitle:  sub,
			CoverURL:  p.PictureSmall,
			Meta:      meta,
			ImportURL: fmt.Sprintf("https://www.deezer.com/playlist/%d", p.ID),
		}
		row.score = scoreUnifiedSearchRow(query, row, i)
		rows = append(rows, row)
	}
	data["Rows"] = rankUnifiedSearchRows(query, rows)
	h.Tmpl.RenderPartial(w, "partials/downloads_results.html", data)
}

func (h *DownloadsHandler) artistReleases(w http.ResponseWriter, r *http.Request) {
	artistID, err := strconv.Atoi(chi.URLParam(r, "id"))
	if err != nil || artistID <= 0 || h.Deemix == nil {
		h.Tmpl.RenderPartial(w, "partials/downloads_results.html", map[string]any{
			"Query": "artist",
			"Error": "Invalid artist.",
		})
		return
	}
	artistName := strings.TrimSpace(r.URL.Query().Get("name"))
	var (
		albums   []deemix.AlbumSearchResult
		tracks   []deemix.SearchResult
		albumErr error
		trackErr error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() { defer wg.Done(); albums, albumErr = h.Deemix.ArtistAlbums(artistID) }()
	go func() { defer wg.Done(); tracks, trackErr = h.Deemix.ArtistTopTracks(artistID) }()
	wg.Wait()

	data := map[string]any{
		"Query":         artistName,
		"ArtistHeading": artistName,
		"DeemixReady":   h.deemixReady(),
	}
	if albumErr != nil && trackErr != nil {
		slog.Warn("artist releases lookup failed", "component", "downloads", "artistId", artistID, "error", albumErr)
		data["Error"] = "Could not load releases from Deezer right now. Try again."
		h.Tmpl.RenderPartial(w, "partials/downloads_results.html", data)
		return
	}

	var rows []unifiedSearchRow
	for _, al := range albums {
		meta := fmt.Sprintf("%d tracks", al.NbTracks)
		if al.NbTracks == 1 {
			meta = "1 track"
		}
		sub := artistName
		if al.RecordType != "" {
			if sub != "" {
				sub += " · " + al.RecordType
			} else {
				sub = al.RecordType
			}
		}
		rows = append(rows, unifiedSearchRow{
			Kind:        "Album",
			Title:       al.Title,
			Subtitle:    sub,
			CoverURL:    al.CoverSmall,
			Meta:        meta,
			DownloadURL: fmt.Sprintf("https://www.deezer.com/album/%d", al.ID),
		})
	}
	for _, t := range tracks {
		sub := t.Artist.Name
		if sub == "" {
			sub = artistName
		}
		if t.Album.Title != "" {
			sub += " · " + t.Album.Title
		}
		meta := ""
		if t.Duration > 0 {
			meta = fmt.Sprintf("%d:%02d", t.Duration/60, t.Duration%60)
		}
		rows = append(rows, unifiedSearchRow{
			Kind:        "Track",
			Title:       t.Title,
			Subtitle:    sub,
			CoverURL:    t.Album.CoverSmall,
			Meta:        meta,
			DownloadURL: fmt.Sprintf("https://www.deezer.com/track/%d", t.ID),
		})
	}
	data["Rows"] = rows
	h.Tmpl.RenderPartial(w, "partials/downloads_results.html", data)
}

func (h *DownloadsHandler) queue(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	isAdmin := logging.Value(db.IsAdmin(h.DB, user.ID))
	if !h.deemixReady() {
		h.renderQueue(w, user.ID, isAdmin, "", "Deemix is not configured yet. Add a Deezer ARL in Settings > Admin > Deemix.")
		return
	}
	logging.Check(r.ParseForm())
	rawURL := strings.TrimSpace(r.FormValue("url"))
	if rawURL == "" {
		h.renderQueue(w, user.ID, isAdmin, "", "Paste a Deezer track or album URL to download.")
		return
	}
	fallbackURL := strings.TrimSpace(r.FormValue("fallbackUrl"))

	queued, err := h.Deemix.QueueDownload(rawURL, fallbackURL)
	if err != nil {
		slog.Warn("manual download queue failed", "component", "downloads", "userId", user.ID, "url", rawURL, "error", err)
		h.renderQueue(w, user.ID, isAdmin, "", err.Error())
		return
	}

	var reconcile *matching.ReconcileTarget
	if _, srv := logging.Value2(musicClient(h.DB, h.PlexAuth.ClientID, user)); srv != nil && srv.LibraryID.Valid {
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
	h.renderQueue(w, user.ID, isAdmin, fmt.Sprintf("Queued: %s", title), "")
}

func (h *DownloadsHandler) queueFragment(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	isAdmin := logging.Value(db.IsAdmin(h.DB, user.ID))
	h.renderQueue(w, user.ID, isAdmin, "", "")
}

func (h *DownloadsHandler) cancel(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	isAdmin := logging.Value(db.IsAdmin(h.DB, user.ID))
	logging.Check(r.ParseForm())
	uuid := strings.TrimSpace(r.FormValue("uuid"))
	if uuid == "" || h.Deemix == nil {
		h.renderQueue(w, user.ID, isAdmin, "", "Download not found in queue.")
		return
	}
	if h.Deemix.CancelDownload(uuid, user.ID, isAdmin) {
		h.renderQueue(w, user.ID, isAdmin, "Download cancelled.", "")
		return
	}
	h.renderQueue(w, user.ID, isAdmin, "", "")
}

func (h *DownloadsHandler) clearCompleted(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	isAdmin := logging.Value(db.IsAdmin(h.DB, user.ID))
	if h.Deemix == nil {
		h.renderQueue(w, user.ID, isAdmin, "", "")
		return
	}
	n := h.Deemix.ClearCompletedQueue(user.ID, isAdmin)
	if n > 0 {
		h.renderQueue(w, user.ID, isAdmin, fmt.Sprintf("Cleared %d finished item(s).", n), "")
		return
	}
	h.renderQueue(w, user.ID, isAdmin, "", "")
}

// queueStream pushes the queue list whenever a download moves, for as long
// as the page is open.
func (h *DownloadsHandler) queueStream(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	isAdmin := logging.Value(db.IsAdmin(h.DB, user.ID))
	var changes <-chan struct{}
	if h.Deemix != nil {
		ch, unsubscribe := h.Deemix.QueueChanged.Subscribe()
		defer unsubscribe()
		changes = ch
	}
	streamFragment(w, r, changes, func(w http.ResponseWriter) bool {
		h.Tmpl.RenderPartial(w, "downloads_queue_items", h.queueData(user.ID, isAdmin))
		return false
	})
}

func (h *DownloadsHandler) queueData(userID int64, isAdmin bool) map[string]any {
	var items []deemix.QueueEntry
	hasActive, hasFinished := false, false
	if h.Deemix != nil {
		items = h.Deemix.ListQueue(userID, isAdmin)
		for _, it := range items {
			if it.Active {
				hasActive = true
			} else {
				hasFinished = true
			}
		}
	}
	return map[string]any{"Items": items, "HasActive": hasActive, "HasFinished": hasFinished}
}

func (h *DownloadsHandler) renderQueue(w http.ResponseWriter, userID int64, isAdmin bool, notice, errMsg string) {
	data := h.queueData(userID, isAdmin)
	data["Notice"], data["Error"] = notice, errMsg
	h.Tmpl.RenderPartial(w, "partials/downloads_queue.html", data)
}
