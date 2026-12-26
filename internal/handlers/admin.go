// Package handlers: admin.go is the admin user-management + stats panels,
// plus the Deemix ARL and Lidarr URL/API-key admin config (both stored via
// internal/db/admin_config.go). The log viewer and the all-users schedule
// list live in admin_logs.go and admin_schedules.go.
//
// There is no standalone /admin page - its tabs live inline on /settings
// (settings.go/settings.html), shown only to admins, so "settings" isn't
// split across two pages with two different tab-bar conventions. Every
// handler here renders just its own panel's fragment (this file's
// render*Panel helpers), never a full page, so a save/action can swap that
// one panel back in without disturbing whichever tab the admin is on.
package handlers

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	youtubetarget "github.com/drevilish/playlist-lab/internal/adapters/youtube"
	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	deemixsvc "github.com/drevilish/playlist-lab/internal/services/deemix"
	lidarrsvc "github.com/drevilish/playlist-lab/internal/services/lidarr"
	"github.com/drevilish/playlist-lab/internal/services/matching"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
	"github.com/drevilish/playlist-lab/internal/services/tmdb"
	"github.com/drevilish/playlist-lab/internal/services/trakt"
)

// Admin config keys, persisted via internal/db/admin_config.go - read once at
// startup (cmd/server/main.go) to seed the Deemix/Lidarr services' Config,
// and written here whenever the admin saves the form.
const (
	configKeyDeemixArl            = "deemix_arl"
	configKeyLidarrURL            = "lidarr_url"
	configKeyLidarrAPIKey         = "lidarr_api_key"
	configKeyLidarrIntegrationKey = "lidarr_integration_key"
	configKeyYouTubeClientID      = "youtube_client_id"
	configKeyYouTubeSecret        = "youtube_client_secret"
	configKeyYouTubeRedirect      = "youtube_redirect_uri"
	// configKeyTMDbAPIKey/configKeyTVDbAPIKey/configKeyTraktAPIKey must
	// match scheduler.go's tmdbAdminConfigKey/tvdbAdminConfigKey/
	// traktAdminConfigKey - duplicated rather than imported to avoid a
	// handlers<->scheduler import cycle (handlers already imports scheduler
	// for RefreshCollection). IMDb/Letterboxd need no key (scraping only),
	// so there's no admin config for them.
	configKeyTMDbAPIKey  = "tmdb_api_key"
	configKeyTVDbAPIKey  = "tvdb_api_key"
	configKeyTraktAPIKey = "trakt_api_key"
)

type AdminHandler struct {
	DB            *sql.DB
	Tmpl          *Templates
	Notifications *notifications.Store
	Queue         *actionqueue.Queue
	Deemix        *deemixsvc.Service
	Lidarr        *lidarrsvc.Service
	YouTube       *youtubetarget.Target
	deemixArlMu   sync.Mutex
}

func RegisterAdmin(r chi.Router, mw *auth.Middleware, h *AdminHandler) {
	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Use(mw.RequireAdmin)
		r.Get("/admin/stats", h.statsPanel)
		r.Get("/admin/users-list", h.usersPanel)
		r.Get("/admin/missing-list", h.missingList)
		r.Get("/admin/deemix", h.deemixPanel)
		r.Get("/admin/lidarr", h.lidarrPanel)
		r.Get("/admin/youtube", h.youtubePanel)
		for _, p := range keyPanels {
			r.Get("/admin/"+p.Slug, func(w http.ResponseWriter, r *http.Request) { h.renderKeyPanel(w, p, "", "") })
			r.Post("/admin/"+p.Slug+"/config", func(w http.ResponseWriter, r *http.Request) { h.saveKeyConfig(w, r, p) })
		}
		r.Post("/admin/users/{userID}/enable", h.enableUser)
		r.Post("/admin/users/{userID}/disable", h.disableUser)
		r.Post("/admin/users/{userID}/promote", h.promoteUser)
		r.Post("/admin/users/{userID}/demote", h.demoteUser)
		r.Post("/admin/users/{userID}/delete", h.deleteUser)
		r.Post("/admin/missing/deemix-download", h.deemixDownload)
		r.Post("/admin/missing/deemix-all", h.deemixAll)
		r.Post("/admin/deemix/arl", h.saveDeemixArl)
		r.Post("/admin/deemix/arl/check", h.checkDeemixArl)
		r.Post("/admin/deemix/settings", h.saveDeemixSettings)
		r.Post("/admin/lidarr/config", h.saveLidarrConfig)
		r.Post("/admin/lidarr/integration-key", h.updateLidarrIntegrationKey)
		r.Post("/admin/youtube/config", h.saveYouTubeConfig)
	})
}

// statsPanel backs the Statistics tab's lazy-loaded (hx-trigger="revealed")
// fragment - see missingList's comment for why these all load on reveal
// rather than with the page.
//
// Each stat tile also gets a small inline-SVG sparkline, plus one larger
// trend chart lower on the panel. Both are built
// from daily buckets of timestamp columns this app already writes for its
// own reasons (internal/db/admin_stats.go) - no new metrics tracking was
// added just to feed a chart.
func (h *AdminHandler) statsPanel(w http.ResponseWriter, r *http.Request) {
	userCount := logging.Value(db.GetUserCount(h.DB))
	playlistCount := logging.Value(db.GetPlaylistCount(h.DB))
	missingCount := logging.Value(db.GetMissingTrackCount(h.DB))
	users := logging.Value(db.GetAllUsers(h.DB))

	thirtyDaysAgo := time.Now().AddDate(0, 0, -30).UnixMilli()
	activeUsers := 0
	for _, u := range users {
		if u.LastLogin >= thirtyDaysAgo {
			activeUsers++
		}
	}

	const sparklineDays = 14
	userSignups := logging.Value(db.GetUserSignupsByDay(h.DB, sparklineDays))
	activeByDay := logging.Value(db.GetActiveUsersByDay(h.DB, sparklineDays))
	playlistsByDay := logging.Value(db.GetPlaylistsCreatedByDay(h.DB, sparklineDays))
	missingByDay := logging.Value(db.GetMissingTracksAddedByDay(h.DB, sparklineDays))
	execTrend := logging.Value(db.GetScheduleExecutionTrend(h.DB, sparklineDays))

	h.Tmpl.RenderPartial(w, "partials/admin_stats.html", map[string]any{
		"Stats": map[string]int{
			"TotalUsers":     userCount,
			"ActiveUsers":    activeUsers,
			"TotalPlaylists": playlistCount,
			"TotalMissing":   missingCount,
		},
		"UserSparkline":     sparklinePoints(userSignups),
		"ActiveSparkline":   sparklinePoints(activeByDay),
		"PlaylistSparkline": sparklinePoints(playlistsByDay),
		"MissingSparkline":  sparklinePoints(missingByDay),
		"SparklineWidth":    sparklineWidth,
		"SparklineHeight":   sparklineHeight,
		"TrendChart":        buildScheduleTrendChart(execTrend),
		"TrendChartWidth":   trendChartWidth,
		"TrendChartHeight":  trendChartViewHeight,
	})
}

// Sparklines and the one larger trend chart on the Statistics tab are plain
// inline SVG, not a charting library: this app is server-rendered Go
// templates + htmx with no JS framework or bundler, and charting libraries
// like TanStack Charts ship only framework adapters (React/Solid/Vue), so
// adopting one would mean a full JS framework + build step for one page. A
// sparkline is a handful of points on an SVG <polyline>, styled with the
// theme tokens (--accent-teal/--error series, --border gridlines,
// --font-mono labels).
const (
	sparklineWidth  = 100
	sparklineHeight = 28

	trendChartWidth      = 640
	trendPlotHeight      = 120
	trendChartViewHeight = 156 // plot area plus room for the day-label row
)

// sparklinePoints turns a daily count series into an SVG <polyline> points
// attribute, scaled to sparklineWidth x sparklineHeight with the series max
// pinned to the top edge.
func sparklinePoints(series []db.DayCount) string {
	counts := make([]int, len(series))
	for i, s := range series {
		counts[i] = s.Count
	}
	return polylinePoints(counts, sparklineWidth, sparklineHeight)
}

// polylinePoints scales a series of non-negative counts into "x,y x,y ..."
// SVG polyline points within width x height, oldest point at x=0.
func polylinePoints(counts []int, width, height float64) string {
	maxVal := 1
	for _, c := range counts {
		if c > maxVal {
			maxVal = c
		}
	}
	return polylinePointsScaled(counts, maxVal, width, height)
}

func polylinePointsScaled(counts []int, maxVal int, width, height float64) string {
	n := len(counts)
	if n == 0 {
		return ""
	}
	if maxVal < 1 {
		maxVal = 1
	}
	pts := make([]string, n)
	for i, c := range counts {
		x := 0.0
		if n > 1 {
			x = float64(i) / float64(n-1) * width
		}
		y := height - (float64(c)/float64(maxVal))*height
		pts[i] = fmt.Sprintf("%.1f,%.1f", x, y)
	}
	return strings.Join(pts, " ")
}

// trendChartData is the precomputed SVG geometry for the Statistics tab's
// one larger chart - everything arithmetic happens here rather than in the
// template, matching this codebase's "templates stay markup-only" pattern
// (see admin_logs.go's parseEntry comment).
type trendChartData struct {
	SucceededPoints string
	FailedPoints    string
	Max             int
	HalfY           float64
	LabelY          float64
	DayLabels       []trendDayLabel
}

type trendDayLabel struct {
	X      float64
	Label  string
	Anchor string // SVG text-anchor - "start"/"end" for the edge labels so they don't clip past the viewBox, "middle" otherwise
}

// buildScheduleTrendChart renders schedule_executions' daily succeeded/
// failed counts as the two series of the dashboard's sync-activity chart -
// the most directly useful single trend for an admin here, and the closest
// existing proxy for "active syncs"/"error count" metrics.
func buildScheduleTrendChart(trend []db.ScheduleExecutionTrend) trendChartData {
	n := len(trend)
	succeeded := make([]int, n)
	failed := make([]int, n)
	max := 1
	for i, t := range trend {
		succeeded[i] = t.Succeeded
		failed[i] = t.Failed
		if t.Succeeded > max {
			max = t.Succeeded
		}
		if t.Failed > max {
			max = t.Failed
		}
	}

	data := trendChartData{
		SucceededPoints: polylinePointsScaled(succeeded, max, trendChartWidth, trendPlotHeight),
		FailedPoints:    polylinePointsScaled(failed, max, trendChartWidth, trendPlotHeight),
		Max:             max,
		HalfY:           trendPlotHeight / 2,
		LabelY:          trendPlotHeight + 18,
	}

	if n == 0 {
		return data
	}
	labelIdxs := []int{0}
	if n > 2 {
		labelIdxs = append(labelIdxs, n/2)
	}
	if n > 1 {
		labelIdxs = append(labelIdxs, n-1)
	}
	for _, i := range labelIdxs {
		x := 0.0
		anchor := "middle"
		if n > 1 {
			x = float64(i) / float64(n-1) * trendChartWidth
			if i == 0 {
				anchor = "start"
			} else if i == n-1 {
				anchor = "end"
			}
		}
		label := trend[i].Day
		if d, err := time.Parse("2006-01-02", trend[i].Day); err == nil {
			label = d.Format("2 Jan")
		}
		data.DayLabels = append(data.DayLabels, trendDayLabel{X: x, Label: label, Anchor: anchor})
	}
	return data
}

// missingList backs the Missing Tracks tab's lazy-loaded (hx-trigger=
// "revealed") fragment - split out of the main page render so hundreds of
// rows aren't built into every /settings load regardless of which tab is
// active, same pattern Schedules/Logs already use in this file.
func (h *AdminHandler) missingList(w http.ResponseWriter, r *http.Request) {
	missingStats := logging.Value(db.GetMissingTrackStats(h.DB))
	h.Tmpl.RenderPartial(w, "partials/admin_missing.html", map[string]any{"MissingStats": missingStats})
}

func (h *AdminHandler) usersPanel(w http.ResponseWriter, r *http.Request) {
	h.renderUsersPanel(w, r, "")
}

// renderUsersPanel loads the current users list and renders just the Users
// tab's own panel, optionally with an error banner from a just-failed
// action - every user-management handler below funnels back through here
// so the list is always freshly queried rather than patched in place, and
// only that one panel swaps rather than the whole settings page.
//
// The Users tab is cards with filters (a deliberate table->card
// exception, since a user record carries more per-item context
// than a row wants): status (enabled/disabled), role (admin/member) and a
// username search, all read from the request's query/form values so both
// the toolbar's hx-get and a plain page load can drive them. A row action
// (enable/disable/promote/...) re-renders through this same function but
// without re-reading the toolbar (those buttons aren't inside it), so
// filters reset to "all" after an action - acceptable since the list is
// short enough that isn't a real cost, and simpler than threading filter
// state through every action button.
func (h *AdminHandler) renderUsersPanel(w http.ResponseWriter, r *http.Request, errMsg string) {
	users, err := db.GetAllUsers(h.DB)
	if err != nil && errMsg == "" {
		errMsg = err.Error()
	}

	status := r.URL.Query().Get("status")
	role := r.URL.Query().Get("role")
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))

	filtered := make([]db.AdminUserRow, 0, len(users))
	for _, u := range users {
		if status == "enabled" && !u.IsEnabled {
			continue
		}
		if status == "disabled" && u.IsEnabled {
			continue
		}
		if role == "admin" && !u.IsAdmin {
			continue
		}
		if role == "member" && u.IsAdmin {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(u.PlexUsername), q) {
			continue
		}
		filtered = append(filtered, u)
	}

	h.Tmpl.RenderPartial(w, "partials/admin_users_panel.html", map[string]any{
		"Error":        errMsg,
		"Users":        filtered,
		"TotalUsers":   len(users),
		"FilterQ":      r.URL.Query().Get("q"),
		"FilterStatus": status,
		"FilterRole":   role,
	})
}

func (h *AdminHandler) deemixPanel(w http.ResponseWriter, r *http.Request) {
	h.renderDeemixPanel(w, r, "")
}

func (h *AdminHandler) renderDeemixPanel(w http.ResponseWriter, r *http.Request, errMsg string) {
	h.renderDeemixPanelWithNotice(w, r, errMsg, "")
}

func (h *AdminHandler) renderDeemixPanelWithNotice(w http.ResponseWriter, r *http.Request, errMsg, notice string) {
	h.Tmpl.RenderPartial(w, "partials/admin_deemix_panel.html", map[string]any{
		"Error":     errMsg,
		"Notice":    notice,
		"DeemixArl": h.Deemix.ARL(),
		"ArlStatus": h.Deemix.LastArlCheck(),
		"Settings":  h.Deemix.Settings(),
	})
}

func (h *AdminHandler) lidarrPanel(w http.ResponseWriter, r *http.Request) {
	h.renderLidarrPanel(w, r, "", "")
}

func (h *AdminHandler) renderLidarrPanel(w http.ResponseWriter, r *http.Request, errMsg, generatedKey string) {
	lidarrCfg := h.Lidarr.GetConfig()
	baseURL := baseURLOf(r)
	h.Tmpl.RenderPartial(w, "partials/admin_lidarr_panel.html", map[string]any{
		"Error":                    errMsg,
		"LidarrURL":                lidarrCfg.URL,
		"LidarrAPIKey":             lidarrCfg.APIKey,
		"IntegrationKeyConfigured": lidarrCfg.IntegrationKey != "",
		"GeneratedIntegrationKey":  generatedKey,
		"APIBaseURL":               baseURL,
		"WebhookURL":               baseURL + "/api/lidarr/webhook",
	})
}

// keyPanel is one of Collections' external-list builder providers that needs
// a single admin-entered key - unlike Lidarr/YouTube,
// there's no long-lived service object to update in place, since
// scheduler.go's resolveExternalListTargets just reads admin_config fresh on
// every refresh. IMDb and Letterboxd need no key at all (scraping only), so
// they have no admin panel here.
type keyPanel struct {
	Slug, Name, ConfigKey string
	Label, Term, Hint     string // field label, noun used in messages, empty-field placeholder
	// Validate, when set, tests a saved key against the provider's own API
	// so an admin finds out right away if it's stale/mistyped instead of
	// only when a scheduled collection refresh silently fails. TVDb has none.
	Validate func(key string) error
}

var keyPanels = []keyPanel{
	{"tmdb", "TMDb", configKeyTMDbAPIKey, "API Key", "API key", "Settings > API in your TMDb account",
		func(k string) error { return tmdb.NewClient(k).ValidateKey() }},
	{"tvdb", "TVDb", configKeyTVDbAPIKey, "API Key", "API key", "thetvdb.com/api-information", nil},
	{"trakt", "Trakt", configKeyTraktAPIKey, "Client ID", "Client ID", "trakt.tv/oauth/applications",
		func(k string) error { return trakt.NewClient(k).ValidateKey() }},
}

func (h *AdminHandler) renderKeyPanel(w http.ResponseWriter, p keyPanel, errMsg, notice string) {
	apiKey, _ := logging.Value2(db.GetAdminConfig(h.DB, p.ConfigKey))
	h.Tmpl.RenderPartial(w, "partials/admin_key_panel.html", map[string]any{
		"Panel":  p,
		"Error":  errMsg,
		"Notice": notice,
		"APIKey": apiKey,
	})
}

// submittedSecret reads a secret field. Secrets are never sent back to the
// browser (masked, no reveal), so a blank field means
// "keep the saved one"; the panel's Remove button (clear=1) clears it.
func submittedSecret(r *http.Request, field, saved string) string {
	if v := strings.TrimSpace(r.FormValue(field)); v != "" || r.FormValue("clear") == "1" {
		return v
	}
	return saved
}

func (h *AdminHandler) saveKeyConfig(w http.ResponseWriter, r *http.Request, p keyPanel) {
	admin := auth.CurrentUser(r)
	logging.Check(r.ParseForm())
	title := "Save " + p.Name + " " + p.Term
	saved, _ := logging.Value2(db.GetAdminConfig(h.DB, p.ConfigKey))
	apiKey := submittedSecret(r, "apiKey", saved)
	if err := db.SetAdminConfig(h.DB, p.ConfigKey, apiKey); err != nil {
		slog.Error("failed to save "+p.Name+" config", "error", err, "adminId", admin.ID)
		h.Notifications.Add(admin.ID, notifications.TypeAction, title, err.Error(), notifications.StatusError, nil)
		h.renderKeyPanel(w, p, err.Error(), "")
		return
	}
	if p.Validate == nil {
		h.Notifications.Add(admin.ID, notifications.TypeAction, title, "Saved", notifications.StatusSuccess, nil)
		h.renderKeyPanel(w, p, "", "")
		return
	}
	if apiKey == "" {
		h.Notifications.Add(admin.ID, notifications.TypeAction, title, "Cleared", notifications.StatusSuccess, nil)
		h.renderKeyPanel(w, p, "", p.Term+" cleared.")
		return
	}
	if err := p.Validate(apiKey); err != nil {
		h.Notifications.Add(admin.ID, notifications.TypeAction, title, "Saved, but failed validation: "+err.Error(), notifications.StatusError, nil)
		h.renderKeyPanel(w, p, "Saved, but this "+p.Term+" doesn't look valid: "+err.Error(), "")
		return
	}
	h.Notifications.Add(admin.ID, notifications.TypeAction, title, "Saved and validated", notifications.StatusSuccess, nil)
	h.renderKeyPanel(w, p, "", p.Term+" saved and validated - it's working.")
}

func (h *AdminHandler) youtubePanel(w http.ResponseWriter, r *http.Request) {
	h.renderYouTubePanel(w, r, "")
}

func (h *AdminHandler) renderYouTubePanel(w http.ResponseWriter, r *http.Request, errMsg string) {
	oauth := h.YouTube.OAuthConfig()
	h.Tmpl.RenderPartial(w, "partials/admin_youtube_panel.html", map[string]any{
		"Error":               errMsg,
		"YouTubeClientID":     oauth.ClientID,
		"YouTubeClientSecret": oauth.ClientSecret,
		"YouTubeRedirectURI":  oauth.RedirectURI,
		"YouTubeConfigured":   oauth.IsConfigured(),
	})
}

func userIDParam(r *http.Request) (int64, error) {
	return strconv.ParseInt(chi.URLParam(r, "userID"), 10, 64)
}

// targetUsername looks up userID's Plex username for a notification's
// detail line, falling back to a bare id if the lookup fails (e.g. the
// user row is already gone by the time deleteUser notifies).
func (h *AdminHandler) targetUsername(userID int64) string {
	if u, err := db.GetUserByID(h.DB, userID); err == nil && u != nil {
		return u.PlexUsername
	}
	return fmt.Sprintf("user #%d", userID)
}

// notifyUserAction posts a bell entry for one of the five user-management
// actions below, success or failure - these are instant DB writes with no
// other on-screen confirmation once the panel re-renders, so this is the
// only record an admin (or a teammate checking the bell later) has of who
// did what to which account.
func (h *AdminHandler) notifyUserAction(adminID int64, title, username string, err error) {
	status, detail := notifications.StatusSuccess, username
	if err != nil {
		status, detail = notifications.StatusError, err.Error()
		slog.Error("admin user action failed", "action", title, "adminId", adminID, "error", err)
	}
	h.Notifications.Add(adminID, notifications.TypeAction, title, detail, status, nil)
}

// userAction runs one user-management action on the {userID} route param and
// re-renders the users panel. selfMsg, when set, blocks the admin from
// applying it to their own account.
func (h *AdminHandler) userAction(w http.ResponseWriter, r *http.Request, title, selfMsg string, act func(*sql.DB, int64) error) {
	admin := auth.CurrentUser(r)
	userID, err := userIDParam(r)
	if err != nil {
		logging.Check(err)
		h.renderUsersPanel(w, r, "Invalid user ID")
		return
	}
	if selfMsg != "" && admin != nil && admin.ID == userID {
		h.renderUsersPanel(w, r, selfMsg)
		return
	}
	username := h.targetUsername(userID)
	err = act(h.DB, userID)
	h.notifyUserAction(admin.ID, title, username, err)
	if err != nil {
		h.renderUsersPanel(w, r, err.Error())
		return
	}
	h.renderUsersPanel(w, r, "")
}

// enableUser does not copy a NULL-token server row: shared Plex friends need
// their own server access_token (resolved during login / /setup), otherwise
// PMS rejects their account token with 401 and loops back to /login.
func (h *AdminHandler) enableUser(w http.ResponseWriter, r *http.Request) {
	h.userAction(w, r, "Enable user", "", db.EnableUser)
}

func (h *AdminHandler) disableUser(w http.ResponseWriter, r *http.Request) {
	h.userAction(w, r, "Disable user", "Cannot disable your own account", func(sqlDB *sql.DB, userID int64) error {
		isAdmin, err := db.IsAdmin(sqlDB, userID)
		if err != nil {
			return err
		}
		if isAdmin {
			return fmt.Errorf("Revoke admin access before disabling this account")
		}
		return db.DisableUser(sqlDB, userID)
	})
}

func (h *AdminHandler) promoteUser(w http.ResponseWriter, r *http.Request) {
	h.userAction(w, r, "Promote to admin", "", func(sqlDB *sql.DB, userID int64) error {
		if err := db.AddAdmin(sqlDB, userID); err != nil {
			return err
		}
		return db.EnableUser(sqlDB, userID)
	})
}

func (h *AdminHandler) demoteUser(w http.ResponseWriter, r *http.Request) {
	h.userAction(w, r, "Revoke admin", "Cannot revoke your own admin access", db.RemoveAdmin)
}

func (h *AdminHandler) deleteUser(w http.ResponseWriter, r *http.Request) {
	h.userAction(w, r, "Delete user", "Cannot delete your own account", db.DeleteUser)
}

// queueDeemixForStat searches deemix for
// one aggregated "most common missing track" row and queue everything that
// clears the match gate. "Various Artists" is a compilation placeholder,
// not a real performer, so those rows are searched by title alone and the
// top few matches are all queued, since one of several artists who
// actually recorded a same-titled track is far more likely to be right
// than a single guess.
func (h *AdminHandler) queueDeemixForStat(adminID int64, title, artist string) int {
	isVariousArtists := strings.EqualFold(strings.TrimSpace(artist), "various artists")
	limit := 1
	searchArtist := artist
	if isVariousArtists {
		limit = 5
		searchArtist = ""
	}
	settings := h.matchingSettings(adminID)
	matches, err := h.Deemix.FindBestMatches(title, searchArtist, settings, limit)
	if err != nil || len(matches) == 0 {
		logging.Check(err)
		return 0
	}
	// No single missing_tracks row to resolve, but the admin's library still
	// needs a scan for the new files to show up in Plex.
	var scan *matching.ReconcileTarget
	if admin, _ := db.GetUserByID(h.DB, adminID); admin != nil {
		if server, _ := db.GetUserMusicServer(h.DB, adminID); server != nil {
			scan = &matching.ReconcileTarget{
				ServerURL: server.ServerURL, PlexToken: plex.ResolveToken(admin.PlexToken, server.AccessToken.String),
				LibraryID: server.LibraryID.String, ServerClientID: server.ServerClientID,
			}
		}
	}
	queued := 0
	for _, m := range matches {
		downloadURL := h.Deemix.ResolveDownloadURL(m.Match)
		isFullAlbum := downloadURL != m.Match.Link
		q, err := h.Deemix.QueueDownload(downloadURL, m.Match.Link)
		if err != nil {
			logging.Check(err)
			continue
		}
		detail := m.Match.Artist.Name
		if isFullAlbum {
			detail += " · full album"
		}
		detail += fmt.Sprintf(" · %d%% match", int(m.Score+0.5))
		h.Deemix.StartDownload(deemixsvc.DownloadRequest{
			UserID: adminID, Title: title, Detail: detail, UUID: q.UUID, AlreadyQueued: q.AlreadyQueued,
			Reconcile: scan,
		})
		queued++
	}
	return queued
}

func (h *AdminHandler) matchingSettings(userID int64) matching.Settings {
	raw := logging.Value(db.GetMatchingSettingsJSON(h.DB, userID))
	return matching.SettingsFromJSON(raw)
}

// deemixDownload searches
// deemix for one aggregated missing-track row (identified by title/artist,
// not a per-user missing_track id, since this stat is aggregated across
// every user) and queue it for download.
func (h *AdminHandler) deemixDownload(w http.ResponseWriter, r *http.Request) {
	admin := auth.CurrentUser(r)
	logging.Check(r.ParseForm())
	title := strings.TrimSpace(r.FormValue("title"))
	artist := r.FormValue("artist")
	if title == "" {
		http.Error(w, "title is required", http.StatusBadRequest)
		return
	}

	h.Queue.Enqueue(admin.ID, "Deemix search: "+title, notifications.TypeDeemix, func(notificationID string) error {
		queued := h.queueDeemixForStat(admin.ID, title, artist)
		if queued == 0 {
			status, detail := notifications.StatusError, fmt.Sprintf("No deemix match good enough for %q", title)
			h.Notifications.Update(admin.ID, notificationID, notifications.Patch{Status: &status, Detail: &detail})
			return nil
		}
		status := notifications.StatusSuccess
		detail := fmt.Sprintf("Queued %d download(s)", queued)
		h.Notifications.Update(admin.ID, notificationID, notifications.Patch{Status: &status, Detail: &detail})
		return nil
	})

	renderNotifications(w, h.Tmpl, h.Notifications, admin.ID, http.StatusOK)
}

// deemixAll queues a whole list
// of "most common missing track" rows as one job, so the notification bell
// stays "in progress" until every search really is done instead of one
// misleadingly-instant "queued N" toast.
func (h *AdminHandler) deemixAll(w http.ResponseWriter, r *http.Request) {
	admin := auth.CurrentUser(r)
	stats, err := db.GetMissingTrackStats(h.DB)
	if err != nil || len(stats) == 0 {
		httpError(w, r, err, "no missing tracks to queue", http.StatusBadRequest)
		return
	}

	h.Queue.Enqueue(admin.ID, fmt.Sprintf("Deemix search: %d track(s)", len(stats)), notifications.TypeDeemix, func(notificationID string) error {
		queued, unmatched := 0, 0
		for i, s := range stats {
			pct := i * 100 / len(stats)
			detail := fmt.Sprintf("Searching deemix - %d of %d: %s - %s", i+1, len(stats), s.Artist, s.Title)
			h.Notifications.Update(admin.ID, notificationID, notifications.Patch{Progress: &pct, Detail: &detail})

			count := h.queueDeemixForStat(admin.ID, s.Title, s.Artist)
			if count > 0 {
				queued += count
			} else {
				unmatched++
			}
		}
		status := notifications.StatusSuccess
		detail := fmt.Sprintf("Queued %d download(s) from %d track(s), %d unmatched", queued, len(stats), unmatched)
		pct := 100
		h.Notifications.Update(admin.ID, notificationID, notifications.Patch{Status: &status, Progress: &pct, Detail: &detail})
		return nil
	})

	renderNotifications(w, h.Tmpl, h.Notifications, admin.ID, http.StatusOK)
}

func (h *AdminHandler) saveDeemixArl(w http.ResponseWriter, r *http.Request) {
	admin := auth.CurrentUser(r)
	if err := r.ParseForm(); err != nil {
		httpError(w, r, err, "invalid form", http.StatusBadRequest)
		return
	}
	clear := r.PostForm.Get("clear") == "1"
	if !r.PostForm.Has("arl") && !clear {
		http.Error(w, "missing Deezer credential field", http.StatusBadRequest)
		return
	}
	arl := strings.TrimSpace(r.PostForm.Get("arl"))
	if clear {
		arl = ""
	} else if arl == "" {
		h.renderDeemixPanel(w, r, "")
		return
	}
	var result *deemixsvc.ArlCheckResult
	if arl != "" {
		check := h.Deemix.ValidateARL(arl)
		if !check.OK {
			h.notifyArlCheck(admin.ID, "Save Deezer ARL", check)
			h.renderDeemixPanel(w, r, check.Error)
			return
		}
		result = &check
	}
	h.deemixArlMu.Lock()
	if err := db.SetAdminConfig(h.DB, configKeyDeemixArl, arl); err != nil {
		h.deemixArlMu.Unlock()
		slog.Error("failed to save deemix ARL", "error", err, "adminId", admin.ID)
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Save Deezer ARL", err.Error(), notifications.StatusError, nil)
		h.renderDeemixPanel(w, r, err.Error())
		return
	}
	h.Deemix.SetARL(arl, result)
	h.deemixArlMu.Unlock()
	if result != nil {
		h.notifyArlCheck(admin.ID, "Save Deezer ARL", *result)
	} else {
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Save Deezer ARL", "Deezer credential cleared", notifications.StatusSuccess, nil)
	}
	h.renderDeemixPanel(w, r, "")
}

// checkDeemixArl re-tests the
// configured ARL against deemix-server right now, rather than waiting for
// the daily job.
func (h *AdminHandler) checkDeemixArl(w http.ResponseWriter, r *http.Request) {
	admin := auth.CurrentUser(r)
	h.notifyArlCheck(admin.ID, "Check Deezer ARL", h.Deemix.CheckArl())
	h.renderDeemixPanel(w, r, "")
}

// notifyArlCheck posts the outcome of a Deezer ARL test (deemix.CheckArl
// already ran, synchronously) as a bell entry.
func (h *AdminHandler) notifyArlCheck(adminID int64, title string, result deemixsvc.ArlCheckResult) {
	status, detail := notifications.StatusSuccess, "ARL is valid"
	if !result.OK {
		status, detail = notifications.StatusError, result.Error
	}
	h.Notifications.Add(adminID, notifications.TypeAction, title, detail, status, nil)
}

// formBool reports whether name was submitted at all - every checkbox in
// admin_deemix_panel.html has value="true" when checked and is simply
// absent from the POST body when unchecked, the standard HTML forms
// behavior, so presence (not the value) is what matters.
func formBool(r *http.Request, name string) bool {
	return r.PostFormValue(name) != ""
}

func formInt(r *http.Request, name string, fallback int) int {
	v, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue(name)))
	if err != nil {
		return fallback
	}
	return v
}

// parseDeemixSettingsForm reads every field admin_deemix_panel.html's
// settings form submits into a deemix.Settings - field-for-field, not
// reflection, so a typo'd `name=` attribute fails obviously (the field
// keeps its old value) rather than silently.
func parseDeemixSettingsForm(r *http.Request) deemixsvc.Settings {
	f := r.PostFormValue
	overwrite := f("overwriteFile")
	if overwrite != deemixsvc.OverwriteYes {
		overwrite = deemixsvc.OverwriteNo
	}
	return deemixsvc.Settings{
		DownloadLocation:         strings.TrimSpace(f("downloadLocation")),
		TracknameTemplate:        f("tracknameTemplate"),
		AlbumTracknameTemplate:   f("albumTracknameTemplate"),
		CreateArtistFolder:       formBool(r, "createArtistFolder"),
		ArtistNameTemplate:       f("artistNameTemplate"),
		CreateAlbumFolder:        formBool(r, "createAlbumFolder"),
		AlbumNameTemplate:        f("albumNameTemplate"),
		CreateCDFolder:           formBool(r, "createCDFolder"),
		CreateSingleFolder:       formBool(r, "createSingleFolder"),
		PadTracks:                formBool(r, "padTracks"),
		PaddingSize:              f("paddingSize"),
		IllegalCharacterReplacer: f("illegalCharacterReplacer"),
		QueueConcurrency:         formInt(r, "queueConcurrency", 3),
		MaxBitrate:               f("maxBitrate"),
		FallbackBitrate:          formBool(r, "fallbackBitrate"),
		LogErrors:                formBool(r, "logErrors"),
		LogSearched:              formBool(r, "logSearched"),
		OverwriteFile:            overwrite,
		EmbeddedArtworkSize:      formInt(r, "embeddedArtworkSize", 800),
		EmbeddedArtworkPNG:       formBool(r, "embeddedArtworkPNG"),
		LocalArtworkSize:         formInt(r, "localArtworkSize", 1200),
		LocalArtworkFormat:       f("localArtworkFormat"),
		SaveArtwork:              formBool(r, "saveArtwork"),
		CoverImageTemplate:       f("coverImageTemplate"),
		SaveArtworkArtist:        formBool(r, "saveArtworkArtist"),
		ArtistImageTemplate:      f("artistImageTemplate"),
		JpegImageQuality:         formInt(r, "jpegImageQuality", 90),
		DateFormat:               f("dateFormat"),
		RemoveAlbumVersion:       formBool(r, "removeAlbumVersion"),
		RemoveDuplicateArtists:   formBool(r, "removeDuplicateArtists"),
		FeaturedToTitle:          f("featuredToTitle"),
		TitleCasing:              f("titleCasing"),
		ArtistCasing:             f("artistCasing"),
		ExecuteCommand:           f("executeCommand"),
		FolderPermissions:        deemixsvc.NormalizeOctalMode(f("folderPermissions"), "0755"),
		FilePermissions:          deemixsvc.NormalizeOctalMode(f("filePermissions"), "0644"),
		Tags: deemixsvc.TagSettings{
			Title:                formBool(r, "tags.title"),
			Artist:               formBool(r, "tags.artist"),
			Artists:              formBool(r, "tags.artists"),
			Album:                formBool(r, "tags.album"),
			Cover:                formBool(r, "tags.cover"),
			TrackNumber:          formBool(r, "tags.trackNumber"),
			TrackTotal:           formBool(r, "tags.trackTotal"),
			DiscNumber:           formBool(r, "tags.discNumber"),
			DiscTotal:            formBool(r, "tags.discTotal"),
			AlbumArtist:          formBool(r, "tags.albumArtist"),
			Genre:                formBool(r, "tags.genre"),
			Year:                 formBool(r, "tags.year"),
			Date:                 formBool(r, "tags.date"),
			Explicit:             formBool(r, "tags.explicit"),
			ISRC:                 formBool(r, "tags.isrc"),
			Length:               formBool(r, "tags.length"),
			Barcode:              formBool(r, "tags.barcode"),
			BPM:                  formBool(r, "tags.bpm"),
			ReplayGain:           formBool(r, "tags.replayGain"),
			Label:                formBool(r, "tags.label"),
			Lyrics:               formBool(r, "tags.lyrics"),
			Copyright:            formBool(r, "tags.copyright"),
			Composer:             formBool(r, "tags.composer"),
			InvolvedPeople:       formBool(r, "tags.involvedPeople"),
			Source:               formBool(r, "tags.source"),
			Rating:               formBool(r, "tags.rating"),
			SaveID3v1:            formBool(r, "tags.saveID3v1"),
			MultiArtistSeparator: f("tags.multiArtistSeparator"),
			CoverDescriptionUTF8: formBool(r, "tags.coverDescriptionUTF8"),
		},
	}
}

// saveDeemixSettings saves the deemix settings form (the equivalent of
// deemix-gui's Settings page) from this app's admin panel: the whole
// settings form is one blob, persisted via admin_config same as the ARL,
// and applied immediately via ReloadSettings so a running download picks up
// the very next queued track's new config with no restart.
func (h *AdminHandler) saveDeemixSettings(w http.ResponseWriter, r *http.Request) {
	admin := auth.CurrentUser(r)
	logging.Check(r.ParseForm())
	settings := parseDeemixSettingsForm(r)
	if err := deemixsvc.SaveSettings(h.DB, settings); err != nil {
		slog.Error("failed to save deemix settings", "error", err, "adminId", admin.ID)
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Save deemix settings", err.Error(), notifications.StatusError, nil)
		h.renderDeemixPanel(w, r, err.Error())
		return
	}
	h.Deemix.ReloadSettings()
	h.Notifications.Add(admin.ID, notifications.TypeAction, "Save deemix settings", "Saved", notifications.StatusSuccess, nil)
	h.renderDeemixPanelWithNotice(w, r, "", "Settings saved.")
}

// saveLidarrConfig persists the Lidarr
// URL and API key used to find/monitor artists and trigger searches.
func (h *AdminHandler) saveLidarrConfig(w http.ResponseWriter, r *http.Request) {
	admin := auth.CurrentUser(r)
	logging.Check(r.ParseForm())
	lidarrURL := strings.TrimSuffix(strings.TrimSpace(r.FormValue("url")), "/")
	if r.FormValue("clear") == "1" && !r.PostForm.Has("url") {
		lidarrURL = h.Lidarr.GetConfig().URL
	}
	apiKey := submittedSecret(r, "apiKey", h.Lidarr.GetConfig().APIKey)
	if err := db.SetAdminConfig(h.DB, configKeyLidarrURL, lidarrURL); err != nil {
		slog.Error("failed to save Lidarr config", "error", err, "adminId", admin.ID)
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Save Lidarr config", err.Error(), notifications.StatusError, nil)
		h.renderLidarrPanel(w, r, err.Error(), "")
		return
	}
	if err := db.SetAdminConfig(h.DB, configKeyLidarrAPIKey, apiKey); err != nil {
		slog.Error("failed to save Lidarr config", "error", err, "adminId", admin.ID)
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Save Lidarr config", err.Error(), notifications.StatusError, nil)
		h.renderLidarrPanel(w, r, err.Error(), "")
		return
	}
	h.Lidarr.SetConfig(lidarrURL, apiKey)
	h.Notifications.Add(admin.ID, notifications.TypeAction, "Save Lidarr config", lidarrURL, notifications.StatusSuccess, nil)
	h.renderLidarrPanel(w, r, "", "")
}

// updateLidarrIntegrationKey generates, rotates, or revokes the API key used
// by Lidarr's import webhook and the Playlist Lab Lidarr plugin.
func (h *AdminHandler) updateLidarrIntegrationKey(w http.ResponseWriter, r *http.Request) {
	admin := auth.CurrentUser(r)
	logging.Check(r.ParseForm())
	if r.FormValue("clear") == "1" {
		if err := db.SetAdminConfig(h.DB, configKeyLidarrIntegrationKey, ""); err != nil {
			slog.Error("failed to revoke Lidarr integration key", "error", err, "adminId", admin.ID)
			h.renderLidarrPanel(w, r, err.Error(), "")
			return
		}
		h.Lidarr.SetIntegrationKey("")
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Lidarr integration key", "Revoked", notifications.StatusSuccess, nil)
		h.renderLidarrPanel(w, r, "", "")
		return
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		slog.Error("failed to generate Lidarr integration key", "error", err, "adminId", admin.ID)
		h.renderLidarrPanel(w, r, err.Error(), "")
		return
	}
	key := hex.EncodeToString(raw[:])
	if err := db.SetAdminConfig(h.DB, configKeyLidarrIntegrationKey, key); err != nil {
		slog.Error("failed to save Lidarr integration key", "error", err, "adminId", admin.ID)
		h.renderLidarrPanel(w, r, err.Error(), "")
		return
	}
	h.Lidarr.SetIntegrationKey(key)
	h.Notifications.Add(admin.ID, notifications.TypeAction, "Lidarr integration key", "Generated new key", notifications.StatusSuccess, nil)
	h.renderLidarrPanel(w, r, "", key)
}

// saveYouTubeConfig saves the Google OAuth client id/secret/redirect URI
// YouTube import matching needs. They're persisted via admin_config like Deemix/
// Lidarr above and applied to the already-constructed youtube.Target
// in-place, so the change takes effect on the very next OAuth attempt.
func (h *AdminHandler) saveYouTubeConfig(w http.ResponseWriter, r *http.Request) {
	admin := auth.CurrentUser(r)
	logging.Check(r.ParseForm())
	clientID := strings.TrimSpace(r.FormValue("clientId"))
	clientSecret := submittedSecret(r, "clientSecret", h.YouTube.OAuthConfig().ClientSecret)
	redirectURI := strings.TrimSpace(r.FormValue("redirectUri"))
	if clientID == "" || clientSecret == "" || redirectURI == "" {
		h.renderYouTubePanel(w, r, "Missing required fields: Client ID, Client Secret, Redirect URI")
		return
	}
	if !strings.Contains(clientID, ".apps.googleusercontent.com") {
		h.renderYouTubePanel(w, r, "Invalid Client ID format. Should end with .apps.googleusercontent.com")
		return
	}
	if !strings.Contains(redirectURI, "/cross-import/oauth/youtube/callback") {
		h.renderYouTubePanel(w, r, "Invalid Redirect URI. Should end with /cross-import/oauth/youtube/callback")
		return
	}
	if err := db.SetAdminConfig(h.DB, configKeyYouTubeClientID, clientID); err != nil {
		slog.Error("failed to save YouTube config", "error", err, "adminId", admin.ID)
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Save YouTube OAuth config", err.Error(), notifications.StatusError, nil)
		h.renderYouTubePanel(w, r, err.Error())
		return
	}
	if err := db.SetAdminConfig(h.DB, configKeyYouTubeSecret, clientSecret); err != nil {
		slog.Error("failed to save YouTube config", "error", err, "adminId", admin.ID)
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Save YouTube OAuth config", err.Error(), notifications.StatusError, nil)
		h.renderYouTubePanel(w, r, err.Error())
		return
	}
	if err := db.SetAdminConfig(h.DB, configKeyYouTubeRedirect, redirectURI); err != nil {
		slog.Error("failed to save YouTube config", "error", err, "adminId", admin.ID)
		h.Notifications.Add(admin.ID, notifications.TypeAction, "Save YouTube OAuth config", err.Error(), notifications.StatusError, nil)
		h.renderYouTubePanel(w, r, err.Error())
		return
	}
	h.YouTube.SetOAuth(youtubetarget.OAuthConfig{ClientID: clientID, ClientSecret: clientSecret, RedirectURI: redirectURI})
	h.Notifications.Add(admin.ID, notifications.TypeAction, "Save YouTube OAuth config", "Saved", notifications.StatusSuccess, nil)
	h.renderYouTubePanel(w, r, "")
}
