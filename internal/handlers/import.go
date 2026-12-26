// Package handlers: import.go is the Import page. The source dropdown
// lists importSources; a pasted link to any other registered source
// (Apple/Tidal/Amazon/Qobuz, which use a headless browser) is routed to it
// by sourceHosts instead. Tracks are read through the same adapters.Registry
// cross-import uses (see importsvc's package doc). File-based import
// (m3u/m3u8/pls/xspf/csv/txt) is a separate upload modal (import_file.go).
//
// The dropdown/URL import here runs as a fire-and-forget queued job. The
// paste-a-URL, review matches, then confirm flow is import_review.go.
package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	"github.com/drevilish/playlist-lab/internal/services/importreview"
	"github.com/drevilish/playlist-lab/internal/services/importsvc"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
	"github.com/drevilish/playlist-lab/internal/services/scrapers"
)

type ImportHandler struct {
	DB            *sql.DB
	PlexAuth      *auth.PlexClient
	Tmpl          *Templates
	Notifications *notifications.Store
	Queue         *actionqueue.Queue
	Registry      *adapters.Registry
	// Reviews backs the preview/review/confirm flow in import_review.go.
	Reviews *importreview.Store
	// PendingFiles backs the file-import modal's flow in import_file.go -
	// set by RegisterImportFile, not a caller-supplied field (nothing
	// outside this package constructs one).
	PendingFiles *pendingFileStore
}

func RegisterImport(r chi.Router, mw *auth.Middleware, h *ImportHandler) {
	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Get("/import", h.page)
		r.Get("/browse", h.page)
		r.Post("/import", h.startImport)
		r.Post("/import/ai", h.startAIImport)
		r.Get("/import/billboard/weeks", h.billboardWeeks)
	})
}

// maxImportFileSize caps an uploaded playlist file at 50MB.
const maxImportFileSize = 50 << 20

// sourceHosts maps a pasted link's host to the source that reads it, so a
// Deezer link imports from Deezer whichever source tab happens to be
// selected. Suffix match: "www.deezer.com" and "deezer.com" both hit.
var sourceHosts = []struct{ host, source string }{
	{"open.spotify.com", "spotify"}, {"spotify.com", "spotify"},
	{"deezer.com", "deezer"}, {"deezer.page.link", "deezer"},
	{"music.apple.com", "apple"},
	{"music.youtube.com", "youtube"}, {"youtube.com", "youtube"}, {"youtu.be", "youtube"},
	{"billboard.com", "billboard"}, {"aria.com.au", "aria"},
	{"listenbrainz.org", "listenbrainz"}, {"last.fm", "lastfm"},
	{"tidal.com", "tidal"}, {"qobuz.com", "qobuz"}, {"music.amazon.com", "amazon"},
}

// importSource is the source to read identifier with: the one its link
// points at when it is a link to a known service, else the picked one.
func (h *ImportHandler) importSource(picked, identifier string) string {
	u, err := url.Parse(strings.TrimSpace(identifier))
	if err != nil || u.Host == "" {
		return picked
	}
	host := strings.ToLower(u.Hostname())
	for _, sh := range sourceHosts {
		if host == sh.host || strings.HasSuffix(host, "."+sh.host) {
			if _, ok := h.Registry.GetSource(sh.source); ok {
				return sh.source
			}
		}
	}
	return picked
}

// importSources lists, in display order, the sources offered in the
// browse/import picker. Deezer is first because its public charts load
// without API credentials. Apple/Tidal/Amazon/Qobuz are registered but
// only reachable by pasting a link (see sourceHosts).
var importSources = []string{
	"deezer", "spotify", "billboard", "aria", "youtube", "listenbrainz", "lastfm",
}

func (h *ImportHandler) page(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	userServer := logging.Value(db.GetUserMusicServer(h.DB, user.ID))

	var sources []adapters.ServiceMeta
	for _, id := range importSources {
		if src, ok := h.Registry.GetSource(id); ok {
			sources = append(sources, src.Meta())
		}
	}

	type countryOption struct{ Code, Name string }
	countries := make([]countryOption, len(scrapers.PopularCountries))
	for i, code := range scrapers.PopularCountries {
		countries[i] = countryOption{Code: code, Name: scrapers.PopularCountryName(code)}
	}
	country := logging.Value(db.GetCountry(h.DB, user.ID))

	data := map[string]any{
		"User": user, "HasServer": userServer != nil && userServer.LibraryID.Valid,
		"Sources":        sources,
		"BillboardYears": billboardYearOptions(),
		"Countries":      countries, "Country": country,
	}
	if IsModalRequest(r) {
		h.Tmpl.RenderModal(w, r, "import", "Import a playlist", data)
		return
	}
	h.Tmpl.RenderPage(w, r, "import", data)
}

// startImport enqueues a fetch+match+create-playlist job for one source
// playlist URL/ID. One route serves every source; only the source string
// differs.
func (h *ImportHandler) startImport(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	if err := r.ParseForm(); err != nil {
		httpError(w, r, err, "invalid form", http.StatusBadRequest)
		return
	}
	identifier := r.FormValue("identifier")
	source := h.importSource(r.FormValue("source"), identifier)
	customName := r.FormValue("playlistName")
	if source == "" || identifier == "" {
		http.Error(w, "Paste a playlist link or ID first.", http.StatusBadRequest)
		return
	}
	if _, ok := h.Registry.GetSource(source); !ok {
		http.Error(w, "unsupported import source: "+source, http.StatusBadRequest)
		return
	}

	userServer, err := db.GetUserMusicServer(h.DB, user.ID)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		httpError(w, r, err, "No music library selected. Please select a library first.", http.StatusBadRequest)
		return
	}

	_, _ = h.Queue.Enqueue(user.ID, "Importing from "+source, notifications.TypeImport, func(notificationID string) error {
		return h.run(context.Background(), user.ID, userServer, source, identifier, customName, notificationID)
	})

	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusOK)
}

// run is the background job body: fetch, match and create the playlist.
// Progress goes through the notification's Detail/Progress fields, same as
// every other background job.
func (h *ImportHandler) run(ctx context.Context, userID int64, userServer *db.UserServer, source, identifier, customName, notificationID string) error {
	user, err := db.GetUserByID(h.DB, userID)
	if err != nil {
		return err
	}
	serverURL := userServer.ServerURL
	token := plex.ResolveToken(user.PlexToken, userServer.AccessToken.String)
	libraryID := userServer.LibraryID.String
	client := plex.NewClient(serverURL, token, h.PlexAuth.ClientID, "Playlist Lab")

	progress := func(phase string, current, total int) {
		detail := phase
		if total > 0 {
			detail = fmt.Sprintf("%s (%d/%d)", phase, current, total)
		}
		h.Notifications.Update(userID, notificationID, notifications.Patch{Detail: &detail})
	}

	result, err := importsvc.ImportPlaylist(ctx, h.Registry, h.DB, client, source, identifier, importsvc.Options{
		UserID: userID, LibraryID: libraryID, CustomName: customName,
	}, progress, func() bool { return false })
	if err != nil {
		return err
	}

	dbPlaylistID, _, err := importsvc.FinalizeImportResult(h.DB, client, source, identifier, userID,
		userServer.ServerClientID, libraryID, result, importsvc.FinalizeOpts{PlaylistName: customName})
	if err != nil {
		status := notifications.StatusError
		detail := err.Error()
		h.Notifications.Update(userID, notificationID, notifications.Patch{Status: &status, Detail: &detail})
		return err
	}
	slog.Info("[Import] Created playlist", "playlistId", dbPlaylistID, "source", source)

	status := notifications.StatusSuccess
	detail := fmt.Sprintf("Created \"%s\" - matched %d of %d tracks", result.PlaylistName, result.MatchedCount, result.TotalCount)
	pct := 100
	h.Notifications.Update(userID, notificationID, notifications.Patch{Status: &status, Detail: &detail, Progress: &pct})
	return nil
}

// billboardHot100Since is the first date the Hot 100 chart was published;
// billboardYearOptions' lower bound.
const billboardHot100Since = 1958

// billboardYearOptions backs the Import page's Billboard year picker
// (chart browsing, not only a raw URL paste box) - descending so the most recent year (the
// one anyone browsing charts most likely wants) sorts first.
func billboardYearOptions() []int {
	current := time.Now().Year()
	years := make([]int, 0, current-billboardHot100Since+1)
	for y := current; y >= billboardHot100Since; y-- {
		years = append(years, y)
	}
	return years
}

// billboardValidDates fetches and caches the Hot 100's own published list of
// every real chart date (not every Saturday - the chart's day-of-week
// convention has changed over its history, so computing dates rather than
// reading the source's own index would silently produce dead links for
// older years). Same GitHub mirror the billboard adapter's FetchTracks
// already reads (internal/adapters/billboard/source.go) - this just adds
// its lightweight index file, not a new data source. Cached for the
// process lifetime plus a day: it only grows by one entry a week.
var (
	billboardDatesMu    sync.Mutex
	billboardDatesCache []string
	billboardDatesAt    time.Time
)

const billboardValidDatesURL = "https://raw.githubusercontent.com/mhollingshead/billboard-hot-100/main/valid_dates.json"

var billboardHTTPClient = &http.Client{Timeout: 15 * time.Second}

func billboardValidDates() ([]string, error) {
	billboardDatesMu.Lock()
	defer billboardDatesMu.Unlock()
	if len(billboardDatesCache) > 0 && time.Since(billboardDatesAt) < 24*time.Hour {
		return billboardDatesCache, nil
	}
	req, err := http.NewRequest(http.MethodGet, billboardValidDatesURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := billboardHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("valid_dates.json: status %d", resp.StatusCode)
	}
	var dates []string
	if err := json.NewDecoder(resp.Body).Decode(&dates); err != nil {
		return nil, err
	}
	billboardDatesCache = dates
	billboardDatesAt = time.Now()
	return dates, nil
}

type billboardWeekOption struct{ URL, Label string }

// billboardWeeks backs the year picker's cascading week <select> (GET
// /import/billboard/weeks?year=YYYY), rendered into the identifier field's
// picker widget in import.html.
func (h *ImportHandler) billboardWeeks(w http.ResponseWriter, r *http.Request) {
	year := r.URL.Query().Get("year")
	dates, err := billboardValidDates()
	if err != nil {
		slog.Error("failed to load Billboard valid dates", "error", err)
		http.Error(w, "Failed to load Billboard chart dates", http.StatusBadGateway)
		return
	}
	var weeks []billboardWeekOption
	for _, d := range dates {
		if !strings.HasPrefix(d, year+"-") {
			continue
		}
		t, err := time.Parse("2006-01-02", d)
		if err != nil {
			continue
		}
		weeks = append(weeks, billboardWeekOption{
			URL:   "https://www.billboard.com/charts/hot-100/" + d + "/",
			Label: t.Format("2 January 2006"),
		})
	}
	h.Tmpl.RenderPartial(w, "partials/billboard_weeks.html", map[string]any{"Weeks": weeks})
}
