package handlers

import (
	"cmp"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	deemixsvc "github.com/drevilish/playlist-lab/internal/services/deemix"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
	"github.com/drevilish/playlist-lab/internal/services/scheduler"
)

type PlaylistsHandler struct {
	DB            *sql.DB
	PlexAuth      *auth.PlexClient
	Tmpl          *Templates
	Notifications *notifications.Store
	Queue         *actionqueue.Queue
	Deemix        *deemixsvc.Service
}

func (h *PlaylistsHandler) deemixReady() bool {
	return h.Deemix != nil && h.Deemix.ARL() != ""
}

func RegisterPlaylists(r chi.Router, mw *auth.Middleware, h *PlaylistsHandler) {
	r.Group(func(r chi.Router) {
		r.Use(mw.RequireAuth)
		r.Get("/", h.index)
		r.Get("/playlists/export", h.exportCSV)
		r.Get("/playlists/{plexId}/preview", h.preview)
		r.Get("/playlists/{plexId}", h.editor)
		r.Put("/playlists/{plexId}/tracks/{trackId}/move", h.moveTrack)
		r.Delete("/playlists/{plexId}/tracks/{trackId}", h.removeTrack)
		r.Delete("/playlists/{plexId}", h.deletePlaylist)
		r.Post("/playlists/bulk-delete", h.bulkDelete)
		r.Put("/editor/columns", h.saveEditorColumns)
		r.Post("/playlists/{plexId}/clone", h.clone)
		r.Post("/playlists/{plexId}/shuffle", h.shuffle)
		r.Post("/playlists/{plexId}/sort", h.sortTracks)
		r.Post("/playlists/{plexId}/dedupe", h.dedupe)
		r.Post("/playlists/{plexId}/split", h.split)
		r.Put("/playlists/{plexId}/rename", h.rename)
		r.Post("/playlists/{plexId}/cover", h.uploadCover)
		r.Get("/playlists/{plexId}/search-tracks", h.searchTracks)
		r.Post("/playlists/{plexId}/tracks", h.addTracks)
		r.Get("/playlists/merge/form", h.mergeForm)
		r.Post("/playlists/merge", h.merge)
		r.Get("/playlists/smart", h.smartPlaylistPage)
		r.Get("/playlists/smart/form", h.smartPlaylistForm)
		r.Get("/playlists/smart/suggest", h.suggestSmartValues)
		r.Post("/playlists/smart/preview", h.previewSmartPlaylist)
		r.Post("/playlists/smart", h.createSmartPlaylist)
		r.Get("/playlists/{plexId}/smart", h.editSmartPlaylistPage)
		r.Post("/playlists/{plexId}/smart", h.updateSmartPlaylist)
		r.Get("/playlists/{plexId}/sources", h.sourcesForm)
		r.Post("/playlists/{plexId}/sources", h.addSource)
		r.Delete("/playlists/{plexId}/sources/{sourceId}", h.deleteSource)
		r.Get("/playlists/{plexId}/share", h.shareForm)
		r.Post("/playlists/{plexId}/share", h.share)
		r.Get("/playlists/shared-with-me", h.sharedWithMe)
	})
}

// plexClient builds a plex.Client for user on server s, resolving whether to
// use their account token or the server-specific one (see plex.ResolveToken).
func plexClient(clientID string, u *db.User, s *db.UserServer) *plex.Client {
	return plex.NewClient(s.ServerURL, plex.ResolveToken(u.PlexToken, s.AccessToken.String), clientID, "Playlist Lab")
}

// musicClient builds a plex.Client for user's selected music server.
// Returns nil, nil, nil if no server is selected yet.
func musicClient(sqlDB *sql.DB, clientID string, user *db.User) (*plex.Client, *db.UserServer, error) {
	userServer, err := db.GetUserMusicServer(sqlDB, user.ID)
	if err != nil || userServer == nil {
		return nil, userServer, err
	}
	return plexClient(clientID, user, userServer), userServer, nil
}

type playlistRow struct {
	PlexID         string
	Name           string
	Source         string
	SourceURL      string
	Sources        []db.PlaylistSource
	CoverURL       string
	TrackCount     int
	Duration       int64
	DBID           int64 // 0 if this playlist was never imported/tracked through Playlist Lab
	CreatedAt      int64 // unix seconds: the import date, else Plex's addedAt
	MissingCount   int
	ScheduleID     int64  // 0 if no refresh schedule exists for this playlist
	Frequency      string // "daily"/"weekly"/"fortnightly"/"monthly"; empty if no schedule
	NextRun        string // display string ("in 3d", "due", ""), see scheduler.NextRun
	NextRunAt      int64  // unix seconds backing NextRun's display string, for sorting; 0 if none
	LastRun        int64  // unix seconds of the schedule's most recent run; 0 if never run
	LastRunStatus  string // "success"/"failed"/"running"; empty if never run
	ScheduleFailed bool
	NeedsAttention bool
	Smart          bool
	DeemixReady    bool
}

func (h *PlaylistsHandler) index(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil {
		slog.Error("failed to load user server", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if userServer == nil {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}

	loaded, err := h.loadPlaylistRows(user, client, userServer.ServerClientID, r.URL.Query())
	if isPlexAuthError(err) {
		redirectToReauth(w, r)
		return
	}
	if err != nil {
		slog.Error("failed to fetch playlists from Plex", "error", err)
		h.Tmpl.RenderPage(w, r, "home", map[string]any{"User": user, "PlexError": true})
		return
	}

	h.Tmpl.RenderPage(w, r, "home", map[string]any{
		"User": user, "Playlists": loaded.Rows, "TotalPlaylists": loaded.TotalPlaylists,
		"TotalMissing": loaded.TotalMissing, "TotalScheduled": loaded.TotalScheduled, "TotalAttention": loaded.TotalAttention,
		"Sort": loaded.SortKey, "Dir": loaded.Dir,
		"Filter": loaded.Filter, "Sources": loaded.Sources,
		"Query": queryState(loaded.Query),
	})
}

// loadedPlaylistRows bundles everything the Playlists table needs to
// render, either as the page itself (index) or as a CSV export
// (exportCSV) of the exact same filtered/sorted rows - one query+filter+
// sort implementation instead of two that could drift apart.
type loadedPlaylistRows struct {
	Rows                                         []playlistRow
	TotalPlaylists, TotalMissing, TotalScheduled int
	TotalAttention                               int
	Filter                                       rowFilter
	Sources                                      []string
	SortKey, Dir                                 string
	Query                                        url.Values
}

func (h *PlaylistsHandler) loadPlaylistRows(user *db.User, client *plex.Client, serverClientID string, q url.Values) (loadedPlaylistRows, error) {
	plexPlaylists, err := client.GetPlaylists()
	if err != nil {
		return loadedPlaylistRows{}, err
	}

	tracked, err := db.GetUserPlaylistsForServer(h.DB, user.ID, serverClientID)
	if err != nil {
		slog.Error("failed to load tracked playlists", "error", err)
	}
	trackedByPlexID := make(map[string]db.Playlist, len(tracked))
	for _, p := range tracked {
		trackedByPlexID[p.PlexPlaylistID] = p
	}

	missingTracks, err := db.GetUserMissingTracks(h.DB, user.ID)
	if err != nil {
		slog.Error("failed to load missing tracks", "error", err)
	}
	missingCountByPlaylistID := make(map[int64]int, len(missingTracks))
	for _, t := range missingTracks {
		missingCountByPlaylistID[t.PlaylistID]++
	}

	schedules, err := db.GetUserSchedules(h.DB, user.ID)
	if err != nil {
		slog.Error("failed to load schedules", "error", err)
	}
	scheduleByPlaylistID := make(map[int64]db.Schedule, len(schedules))
	totalScheduled := 0
	for _, s := range schedules {
		if s.PlaylistID.Valid {
			scheduleByPlaylistID[s.PlaylistID.Int64] = s
			if s.ScheduleType == "playlist_refresh" {
				totalScheduled++
			}
		}
	}

	// latestStatus maps schedule ID -> its most recent execution's status,
	// so a schedule whose last run failed can flag its playlist as needing
	// attention.
	latestStatus, err := db.GetLatestExecutionStatuses(h.DB, user.ID)
	if err != nil {
		slog.Error("failed to load schedule execution statuses", "error", err)
	}

	deemixReady := h.deemixReady()
	trackedIDs := make([]int64, 0, len(trackedByPlexID))
	for _, t := range trackedByPlexID {
		trackedIDs = append(trackedIDs, t.ID)
	}
	sourcesByPlaylistID, err := db.GetPlaylistSourcesByPlaylistIDs(h.DB, trackedIDs)
	if err != nil {
		slog.Error("failed to load playlist sources", "error", err)
	}

	var rows []playlistRow
	totalMissing, totalAttention := len(missingTracks), 0
	for _, p := range plexPlaylists {
		if p.PlaylistType != "audio" {
			continue
		}
		row := playlistRow{
			PlexID: p.RatingKey, Name: cleanPlaylistName(p.Title),
			Source: "plex", TrackCount: p.LeafCount, Duration: p.Duration,
			CoverURL: ImageProxyURL(p.Composite),
			// Plex's own added date, so playlists made outside Playlist Lab
			// still sort and filter by date; an imported one's DB date wins.
			CreatedAt:   p.AddedAt,
			Smart:       p.Smart,
			DeemixReady: deemixReady,
		}
		if t, ok := trackedByPlexID[p.RatingKey]; ok {
			row.Source = t.Source
			row.SourceURL = t.SourceURL.String
			row.Sources = sourcesByPlaylistID[t.ID]
			row.DBID = t.ID
			if t.CreatedAt != 0 {
				row.CreatedAt = t.CreatedAt
			}
			row.MissingCount = missingCountByPlaylistID[t.ID]
			if s, ok := scheduleByPlaylistID[t.ID]; ok {
				row.ScheduleID = s.ID
				row.Frequency = s.Frequency
				row.NextRun, row.NextRunAt = nextRunRelative(s)
				last := latestStatus[s.ID]
				row.ScheduleFailed = last.Status == "failed"
				row.LastRun = last.StartedAt
				row.LastRunStatus = last.Status
			}
		}
		row.NeedsAttention = row.MissingCount > 0 || row.ScheduleFailed
		if row.NeedsAttention {
			totalAttention++
		}
		rows = append(rows, row)
	}

	// Stat tiles describe the whole library, so they're already tallied
	// above - filtering only narrows the table below them.
	f := rowFilter{
		Search:      strings.TrimSpace(q.Get("q")),
		Source:      q.Get("fSource"),
		Missing:     q.Get("fMissing"),
		Schedule:    q.Get("fSchedule"),
		TracksMin:   q.Get("fTracksMin"),
		TracksMax:   q.Get("fTracksMax"),
		DurationMin: q.Get("fDurationMin"),
		DurationMax: q.Get("fDurationMax"),
		NextRun:     q.Get("fNextRun"),
		LastRun:     q.Get("fLastRun"),
		AddedAfter:  q.Get("fAddedAfter"),
		AddedBefore: q.Get("fAddedBefore"),
		Attention:   q.Get("fAttention"),
	}
	// Built from the unfiltered set: filtering by a source must not collapse
	// the dropdown down to only the source already chosen.
	sources := distinctSources(rows)
	totalPlaylists := len(rows)
	rows = filterRows(rows, f)
	// Default (no explicit ?sort=) is newest-added first, not whatever
	// order Plex happened to return - a column header click still starts
	// its own asc/desc toggle from scratch via SortHref, unaffected by
	// this default.
	sortKey, dir := q.Get("sort"), q.Get("dir")
	if sortKey == "" {
		sortKey, dir = "dateAdded", "desc"
	}
	sortRows(rows, sortKey, dir)

	return loadedPlaylistRows{
		Rows: rows, TotalPlaylists: totalPlaylists, TotalMissing: totalMissing,
		TotalScheduled: totalScheduled, TotalAttention: totalAttention,
		Filter: f, Sources: sources, SortKey: sortKey, Dir: dir, Query: q,
	}, nil
}

// exportCSV streams the Playlists table's current filtered/sorted rows as
// CSV - the same columns the table shows, minus the
// actions column. ponytail: encoding/csv straight to the response writer,
// no export-format registry like export.go's playlist-track exporter -
// this table only ever needs the one format.
func (h *PlaylistsHandler) exportCSV(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	loaded, err := h.loadPlaylistRows(user, client, userServer.ServerClientID, r.URL.Query())
	if err != nil {
		http.Error(w, "Failed to load playlists", http.StatusBadGateway)
		return
	}

	// Called from the bulk-actions bar's "Export Selected" button (a GET
	// form submit, so checked ids arrive as repeated ?id= params, same as
	// Backup/Merge/Delete Selected reading them from a POST body) - scoped
	// to just those rows so its behavior matches every other button in that
	// bar rather than silently exporting the whole filtered table.
	rows := loaded.Rows
	if ids := r.URL.Query()["id"]; len(ids) > 0 {
		wanted := make(map[string]bool, len(ids))
		for _, id := range ids {
			wanted[id] = true
		}
		filtered := make([]playlistRow, 0, len(ids))
		for _, row := range rows {
			if wanted[row.PlexID] {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}

	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", `attachment; filename="playlists.csv"`)
	cw := csv.NewWriter(w)
	cw.Write([]string{"Playlist Name", "Date Added", "Source", "Tracks", "Duration", "Missing Tracks", "Schedule", "Next Run", "Last Run"})
	for _, row := range rows {
		dateAdded, schedule, nextRun, lastRun := "", "off", "", ""
		if row.DBID != 0 {
			dateAdded = dateFromUnix(row.CreatedAt)
		}
		if row.ScheduleID != 0 {
			schedule = row.Frequency
		}
		if row.NextRun != "" {
			nextRun = row.NextRun
		}
		if row.LastRun != 0 {
			lastRun = dateFromUnix(row.LastRun)
			if row.LastRunStatus != "" {
				lastRun += " (" + row.LastRunStatus + ")"
			}
		}
		cw.Write([]string{
			row.Name, dateAdded, row.Source, strconv.Itoa(row.TrackCount), formatPlaylistDuration(row.Duration),
			strconv.Itoa(row.MissingCount), schedule, nextRun, lastRun,
		})
	}
	cw.Flush()
}

// preview renders GET /playlists/{plexId}/preview - the Playlists table's
// row-click expando: a lightweight, read-only track list,
// not the full Editor. Reuses the same client.GetPlaylistTracks the Editor
// page (h.editor) and clone() already call - no new Plex API surface.
func (h *PlaylistsHandler) preview(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil {
		h.Tmpl.RenderPartial(w, "partials/playlist_preview.html", map[string]any{"Error": true})
		return
	}
	tracks, err := client.GetPlaylistTracks(plexID)
	if err != nil {
		slog.Error("failed to fetch playlist tracks for preview", "error", err, "plexId", plexID)
		h.Tmpl.RenderPartial(w, "partials/playlist_preview.html", map[string]any{"Error": true})
		return
	}
	h.Tmpl.RenderPartial(w, "partials/playlist_preview.html", map[string]any{"Tracks": toTrackRows(tracks)})
}

// queryState lets templates build a link that changes exactly one query
// param while preserving every other one already in the URL (sort, filters,
// search) - sortHref used to always reset to bare "?sort=X&dir=Y", silently
// dropping any active filter every time a column header was clicked.
// Builders shallow-clone it (maps.Clone): Set/Del replace whole slices, so
// the shared ones are never mutated.
type queryState url.Values

// With returns "/?..." with key set to val (or removed, if val is ""),
// every other current param untouched.
func (q queryState) With(key, val string) string {
	v := maps.Clone(url.Values(q))
	if val == "" {
		v.Del(key)
	} else {
		v.Set(key, val)
	}
	return "/?" + v.Encode()
}

// Encode is the current query string, for links that keep every filter.
func (q queryState) Encode() string { return url.Values(q).Encode() }

// Without drops several filter keys at once (the "All" quick filter).
func (q queryState) Without(keys ...string) string {
	v := maps.Clone(url.Values(q))
	for _, k := range keys {
		v.Del(k)
	}
	return "/?" + v.Encode()
}

// WithOnly sets key=val while dropping mutually exclusive filter keys.
func (q queryState) WithOnly(key, val string, drop ...string) string {
	v := maps.Clone(url.Values(q))
	for _, k := range drop {
		v.Del(k)
	}
	if val == "" {
		v.Del(key)
	} else {
		v.Set(key, val)
	}
	return "/?" + v.Encode()
}

// SortHref is sortHref's old toggle-direction logic, now filter-preserving.
func (q queryState) SortHref(key string) string {
	dir := "asc"
	if url.Values(q).Get("sort") == key && url.Values(q).Get("dir") == "asc" {
		dir = "desc"
	}
	v := maps.Clone(url.Values(q))
	v.Set("sort", key)
	v.Set("dir", dir)
	return "/?" + v.Encode()
}

// rowFilter holds the Playlists table's per-column filter dropdowns. Sorting
// already round-trips to the server here (this page renders once per
// request rather than holding client-side table state), so the filters ride
// the same query-string mechanism instead of needing their own.
type rowFilter struct {
	Search      string // matches playlist name, case-insensitive
	Source      string // exact source id ("spotify", "plex", ...); "" = any
	Missing     string // "has" | "none"; "" = any
	Schedule    string // "on" | "off"; "" = any
	TracksMin   string // inclusive; "" = unbounded. Kept as the raw form string
	TracksMax   string // (not int) so an empty/invalid input redisplays as typed.
	DurationMin string // minutes, inclusive; "" = unbounded
	DurationMax string // minutes, inclusive; "" = unbounded
	NextRun     string // "due" | "upcoming" | "none"; "" = any
	LastRun     string // "success" | "failed" | "never"; "" = any
	AddedAfter  string // yyyy-mm-dd, inclusive; "" = unbounded
	AddedBefore string // yyyy-mm-dd, inclusive; "" = unbounded
	Attention   string // "1" = only rows with NeedsAttention; "" = any
}

func (f rowFilter) Active() bool {
	return f.Search != "" || f.Source != "" || f.Missing != "" || f.Schedule != "" ||
		f.TracksMin != "" || f.TracksMax != "" || f.DurationMin != "" || f.DurationMax != "" ||
		f.NextRun != "" || f.LastRun != "" || f.AddedAfter != "" || f.AddedBefore != "" || f.Attention != ""
}

func filterRows(rows []playlistRow, f rowFilter) []playlistRow {
	if !f.Active() {
		return rows
	}
	search := strings.ToLower(f.Search)
	out := rows[:0:0]
	for _, row := range rows {
		if search != "" && !strings.Contains(strings.ToLower(row.Name), search) {
			continue
		}
		if f.Source != "" && !rowMatchesSource(row, f.Source) {
			continue
		}
		if f.Attention == "1" && !row.NeedsAttention {
			continue
		}
		switch f.Missing {
		case "has":
			if row.MissingCount == 0 {
				continue
			}
		case "none":
			if row.MissingCount > 0 {
				continue
			}
		}
		switch f.Schedule {
		case "on":
			if row.ScheduleID == 0 {
				continue
			}
		case "off":
			if row.ScheduleID != 0 {
				continue
			}
		}
		if min, ok := parseIntFilter(f.TracksMin); ok && row.TrackCount < min {
			continue
		}
		if max, ok := parseIntFilter(f.TracksMax); ok && row.TrackCount > max {
			continue
		}
		durationMin := row.Duration / 60000
		if min, ok := parseIntFilter(f.DurationMin); ok && durationMin < int64(min) {
			continue
		}
		if max, ok := parseIntFilter(f.DurationMax); ok && durationMin > int64(max) {
			continue
		}
		switch f.NextRun {
		case "due":
			if row.NextRunAt == 0 || row.NextRunAt > time.Now().Unix() {
				continue
			}
		case "upcoming":
			if row.NextRunAt == 0 || row.NextRunAt <= time.Now().Unix() {
				continue
			}
		case "none":
			if row.NextRunAt != 0 {
				continue
			}
		}
		switch f.LastRun {
		case "success", "failed":
			if row.LastRunStatus != f.LastRun {
				continue
			}
		case "never":
			if row.LastRun != 0 {
				continue
			}
		}
		if t, ok := parseDateFilter(f.AddedAfter); ok && row.CreatedAt < t.Unix() {
			continue
		}
		if t, ok := parseDateFilter(f.AddedBefore); ok && row.CreatedAt >= t.AddDate(0, 0, 1).Unix() {
			continue
		}
		out = append(out, row)
	}
	return out
}

// parseIntFilter parses a rowFilter min/max form field, "" (unset) reporting
// ok=false so the caller leaves that bound unenforced rather than treating a
// blank input as zero.
func parseIntFilter(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	return n, err == nil
}

// parseDateFilter parses a rowFilter date form field (yyyy-mm-dd, the
// browser's native <input type=date> format).
func parseDateFilter(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", raw)
	return t, err == nil
}

// distinctSources lists the sources present so the Source filter only
// offers values that actually match something.
func distinctSources(rows []playlistRow) []string {
	seen := make(map[string]bool, len(rows))
	var out []string
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, row := range rows {
		add(row.Source)
		for _, s := range row.Sources {
			add(s.Source)
		}
	}
	sort.Strings(out)
	return out
}

// sortRows applies the Playlists page's column sort server-side (the page
// renders once per request rather than keeping client-side sort state).
// Unrecognized/empty sort keys leave Plex's original ordering alone.
func sortRows(rows []playlistRow, sortKey, dir string) {
	if sortKey == "" {
		return
	}
	less := func(i, j int) bool {
		switch sortKey {
		case "name":
			return rows[i].Name < rows[j].Name
		case "source":
			return rows[i].Source < rows[j].Source
		case "tracks":
			return rows[i].TrackCount < rows[j].TrackCount
		case "duration":
			return rows[i].Duration < rows[j].Duration
		case "missing":
			return rows[i].MissingCount < rows[j].MissingCount
		// ScheduleID/NextRunAt/LastRun are 0 for an unscheduled/never-run
		// playlist, so - same as every other numeric column above - it
		// simply sorts first ascending, last descending rather than being
		// pinned to one end regardless of direction.
		case "schedule":
			return rows[i].ScheduleID < rows[j].ScheduleID
		case "nextRun":
			return rows[i].NextRunAt < rows[j].NextRunAt
		case "lastRun":
			return rows[i].LastRun < rows[j].LastRun
		case "dateAdded":
			return rows[i].CreatedAt < rows[j].CreatedAt
		default:
			return false
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if dir == "desc" {
			return less(j, i)
		}
		return less(i, j)
	})
}

// nextRunRelative returns a compact
// "due"/"<1h"/"5h"/"3d" form of a schedule's next run, for the playlist
// table's Schedule column. Also returns the raw next-run time as unix
// seconds (0 if none) - the Next Run column sorts on that, since the
// display string doesn't compare chronologically ("5h" < "3d" as text).
func nextRunRelative(s db.Schedule) (string, int64) {
	next, ok := scheduler.NextRun(s, time.Now())
	if !ok {
		return "", 0
	}
	diff := time.Until(next)
	if diff <= 0 {
		return "due", next.Unix()
	}
	if diff < time.Hour {
		return "<1h", next.Unix()
	}
	if diff < 24*time.Hour {
		return fmt.Sprintf("%dh", int(diff.Round(time.Hour).Hours())), next.Unix()
	}
	return fmt.Sprintf("%dd", int(diff.Round(24*time.Hour).Hours()/24)), next.Unix()
}

// cleanPlaylistName strips a duplicated leading prefix Plex sometimes
// produces (e.g. "Chill - Chill Vibes" -> "Chill Vibes"). The prefix must
// equal the remainder's whole first word.
func cleanPlaylistName(name string) string {
	before, after, found := strings.Cut(name, " - ")
	// Only clean when there is EXACTLY one " - ": strings.Cut alone only
	// looks at the first occurrence, so a second " - " later in the title
	// (e.g. "A - A - B") would otherwise get cleaned wrongly.
	if !found || strings.Contains(after, " - ") {
		return name
	}
	firstWord, _, _ := strings.Cut(after, " ")
	if before == firstWord {
		return after
	}
	return name
}

type trackRow struct {
	RatingKey      string
	PlaylistItemID string
	Title          string
	Artist         string
	Album          string
	Codec          string
	Duration       int64 // ms
}

// editorHeader is the Editor page's detail-page header (cover,
// description, stats, schedule live above the track table, since
// there's no separate playlist detail page). Built entirely from fields
// GetPlaylists()/the schedules tables already return - no new backend
// fields. There's no playlist "description" field anywhere in this app's
// Plex client or DB today, so that part of §11.2 is simply omitted rather
// than invented.
type editorHeader struct {
	CoverURL       string
	TrackCount     int
	Duration       int64 // ms, whole playlist
	Source         string
	AddedAt        int64 // unix seconds, 0 if unknown; template renders it via relativeUnix/dateFromUnix
	MissingCount   int
	ScheduleID     int64
	Frequency      string
	NextRun        string
	LastRun        int64
	LastRunStatus  string
	ScheduleFailed bool
}

func (h *PlaylistsHandler) editor(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}

	tracks, err := client.GetPlaylistTracks(plexID)
	if err != nil {
		slog.Error("failed to fetch playlist tracks", "error", err, "plexId", plexID)
		h.Tmpl.RenderPage(w, r, "editor", map[string]any{"PlexError": true})
		return
	}

	// Same lookup clone() uses: GetPlaylists() has no per-item Get, only a
	// full list, but the editor page is opened rarely enough (once per
	// playlist visited) that fetching it isn't worth adding a dedicated
	// client method for. Also doubles as the source of the header's
	// cover/stats below.
	name := plexID
	header := editorHeader{}
	if playlists, err := client.GetPlaylists(); err == nil {
		for _, p := range playlists {
			if p.RatingKey == plexID {
				name = p.Title
				header.CoverURL = ImageProxyURL(p.Composite)
				header.TrackCount = p.LeafCount
				header.Duration = p.Duration
				header.AddedAt = p.AddedAt
				break
			}
		}
	}

	var dbID int64
	if tracked, err := db.GetPlaylistByPlexIDForServer(h.DB, user.ID, userServer.ServerClientID, plexID); err == nil && tracked != nil {
		dbID = tracked.ID
		header.Source = tracked.Source
		// The playlist's own row in Playlist Lab's DB (when it has one) is
		// a more meaningful "date added" than Plex's own addedAt - it's
		// when the user actually started managing it here.
		header.AddedAt = tracked.CreatedAt

		if missing, err := db.GetUserMissingTracks(h.DB, user.ID); err == nil {
			for _, t := range missing {
				if t.PlaylistID == dbID {
					header.MissingCount++
				}
			}
		}

		if s, err := db.GetScheduleByPlaylistID(h.DB, dbID); err == nil && s != nil {
			header.ScheduleID = s.ID
			header.Frequency = s.Frequency
			header.NextRun, _ = nextRunRelative(*s)
			if execs, err := db.GetScheduleExecutions(h.DB, s.ID, 1); err == nil && len(execs) > 0 {
				header.LastRun = execs[0].StartedAt
				header.LastRunStatus = execs[0].Status
				header.ScheduleFailed = execs[0].Status == "failed"
			}
		}
	}

	columnsJSON, _ := db.GetEditorColumnsJSON(h.DB, user.ID)
	h.Tmpl.RenderPage(w, r, "editor", map[string]any{
		"PlexID":            plexID,
		"Name":              name,
		"Tracks":            toTrackRows(tracks),
		"DBID":              dbID,
		"Header":            header,
		"EditorColumnsJSON": columnsJSON,
		"DeemixReady":       h.deemixReady(),
	})
}

// saveEditorColumns persists the Editor page's column show/hide + order
// as user_settings.editor_columns JSON - a per-user
// preference, not per-playlist, so it isn't scoped under /playlists/{id}
// like the rest of this file's routes.
func (h *PlaylistsHandler) saveEditorColumns(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	raw := r.FormValue("columns")
	// Validate it's at least well-formed JSON before it lands in the
	// column - editor.html only ever sends its own JSON.stringify()'d
	// state, so this is a sanity check against a malformed request, not
	// meaningful input validation of the shape itself (loadColumnState's
	// reconciliation against the real COLUMNS list already tolerates a
	// stale/foreign key on read).
	if !json.Valid([]byte(raw)) {
		http.Error(w, "invalid column state", http.StatusBadRequest)
		return
	}
	if err := db.SaveEditorColumnsJSON(h.DB, user.ID, raw); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func toTrackRows(tracks []plex.Track) []trackRow {
	rows := make([]trackRow, len(tracks))
	for i, t := range tracks {
		itemID := ""
		if t.PlaylistItemID != 0 {
			itemID = strconv.Itoa(t.PlaylistItemID)
		}
		rows[i] = trackRow{
			RatingKey: t.RatingKey, PlaylistItemID: itemID,
			Title: t.Title, Artist: t.DisplayArtist(), Album: t.ParentTitle, Codec: t.Codec(),
			Duration: t.Duration,
		}
	}
	return rows
}

func (h *PlaylistsHandler) moveTrack(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	trackID := chi.URLParam(r, "trackId")
	afterID := r.FormValue("afterId")

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	if err := client.MovePlaylistItem(plexID, trackID, afterID); err != nil {
		slog.Error("failed to move track", "error", err)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Reorder track", err.Error(), notifications.StatusError, nil)
		http.Error(w, "Failed to reorder track", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *PlaylistsHandler) removeTrack(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	trackID := chi.URLParam(r, "trackId")

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	if err := client.RemoveFromPlaylist(plexID, trackID); err != nil {
		slog.Error("failed to remove track", "error", err)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Remove track", err.Error(), notifications.StatusError, nil)
		http.Error(w, "Failed to remove track", http.StatusBadGateway)
		return
	}
	if tracked, _ := db.GetPlaylistByPlexIDForServer(h.DB, user.ID, userServer.ServerClientID, plexID); tracked != nil {
		_ = db.TouchPlaylist(h.DB, tracked.ID)
	}
	w.WriteHeader(http.StatusOK)
}

// clone duplicates a Plex playlist
// as a new one with the same tracks. Reuses the same
// BuildLibraryURI/BuildTrackURI/CreatePlaylist pieces adapters/plex/target.go
// already uses for cross-import - a straight copy, no new Plex API surface.
// clone runs through the action queue (like merge/shuffle/sort/dedupe/split
// above): duplicating a playlist means loading every source track, resolving
// the machine identifier, and re-listing playlists to find the source's own
// name - several sequential Plex round trips, the same "can take a while"
// reasoning the other multi-call playlist actions in this file already queue
// for.
func (h *PlaylistsHandler) clone(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}

	h.Queue.Enqueue(user.ID, "Duplicate playlist", notifications.TypeAction, func(notificationID string) error {
		tracks, err := client.GetPlaylistTracks(plexID)
		if err != nil {
			return fmt.Errorf("failed to load playlist tracks: %w", err)
		}
		machineID, err := client.GetMachineIdentifier()
		if err != nil {
			return fmt.Errorf("failed to reach Plex server: %w", err)
		}
		trackURIs := make([]string, len(tracks))
		for i, t := range tracks {
			trackURIs[i] = client.BuildTrackURI(t.RatingKey, machineID)
		}

		playlists, err := client.GetPlaylists()
		if err != nil {
			return fmt.Errorf("failed to load playlists: %w", err)
		}
		var sourceName string
		for _, p := range playlists {
			if p.RatingKey == plexID {
				sourceName = p.Title
				break
			}
		}
		name := sourceName + " (Copy)"
		if _, err := client.CreatePlaylist(name, client.BuildLibraryURI(userServer.LibraryID.String, machineID), trackURIs); err != nil {
			return fmt.Errorf("failed to create cloned playlist: %w", err)
		}
		status := notifications.StatusSuccess
		detail := fmt.Sprintf("Created %q", name)
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Detail: &detail})
		return nil
	})
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusAccepted)
}

func (h *PlaylistsHandler) deletePlaylist(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	if err := deleteOnePlaylist(h.DB, client, user.ID, userServer.ServerClientID, plexID); err != nil {
		slog.Error("failed to delete playlist in Plex", "error", err)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Delete playlist", err.Error(), notifications.StatusError, nil)
		http.Error(w, "Failed to delete playlist", http.StatusBadGateway)
		return
	}
	h.Notifications.Add(user.ID, notifications.TypeAction, "Delete playlist", "Deleted", notifications.StatusSuccess, nil)
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

// deleteOnePlaylist is deletePlaylist's Plex-call-plus-DB-cleanup, factored
// out so bulkDelete (delete Selected on the Playlists page) can run it per
// id without duplicating the logic.
func deleteOnePlaylist(sqlDB *sql.DB, client *plex.Client, userID int64, serverClientID, plexID string) error {
	if err := client.DeletePlaylist(plexID); err != nil {
		return err
	}
	if tracked, _ := db.GetPlaylistByPlexIDForServer(sqlDB, userID, serverClientID, plexID); tracked != nil {
		_ = db.DeletePlaylistRow(sqlDB, tracked.ID)
	}
	return nil
}

// bulkDelete deletes every selected playlist from Plex, tolerating
// individual failures (one bad id shouldn't block the rest).
func (h *PlaylistsHandler) bulkDelete(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	ids := r.Form["id"]
	failed := 0
	for _, id := range ids {
		if err := deleteOnePlaylist(h.DB, client, user.ID, userServer.ServerClientID, id); err != nil {
			slog.Error("bulk delete: failed to delete playlist", "plexId", id, "error", err)
			failed++
		}
	}
	if failed > 0 {
		slog.Warn("bulk delete finished with failures", "failed", failed, "total", len(ids))
		h.Notifications.Add(user.ID, notifications.TypeAction, "Delete playlists", fmt.Sprintf("%d of %d failed", failed, len(ids)), notifications.StatusError, nil)
	} else {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Delete playlists", fmt.Sprintf("Deleted %d", len(ids)), notifications.StatusSuccess, nil)
	}
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

// mergeForm renders the modal for picking 2+ playlists to merge into one
// live multi-source Plex playlist.
func (h *PlaylistsHandler) mergeForm(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server/library selected", http.StatusBadRequest)
		return
	}
	plexPlaylists, err := client.GetPlaylists()
	if err != nil {
		http.Error(w, "failed to load playlists from Plex", http.StatusBadGateway)
		return
	}
	tracked, _ := db.GetUserPlaylistsForServer(h.DB, user.ID, userServer.ServerClientID)
	trackedByPlexID := make(map[string]db.Playlist, len(tracked))
	trackedIDs := make([]int64, 0, len(tracked))
	for _, t := range tracked {
		trackedByPlexID[t.PlexPlaylistID] = t
		trackedIDs = append(trackedIDs, t.ID)
	}
	sourcesByID, _ := db.GetPlaylistSourcesByPlaylistIDs(h.DB, trackedIDs)

	type mergeOption struct {
		PlexID      string
		Name        string
		Source      string
		SourceCount int
		TrackCount  int
		HasSource   bool
	}
	var options []mergeOption
	for _, p := range plexPlaylists {
		if p.PlaylistType != "audio" {
			continue
		}
		opt := mergeOption{
			PlexID: p.RatingKey, Name: cleanPlaylistName(p.Title),
			Source: "plex", TrackCount: p.LeafCount,
		}
		if t, ok := trackedByPlexID[p.RatingKey]; ok {
			opt.Source = t.Source
			if srcs := sourcesByID[t.ID]; len(srcs) > 0 {
				opt.SourceCount = len(srcs)
				opt.HasSource = true
			} else if t.SourceURL.Valid && t.SourceURL.String != "" {
				opt.SourceCount = 1
				opt.HasSource = true
			}
		}
		options = append(options, opt)
	}
	sort.Slice(options, func(i, j int) bool {
		return strings.ToLower(options[i].Name) < strings.ToLower(options[j].Name)
	})
	h.Tmpl.RenderPartial(w, "partials/merge_playlists_modal.html", map[string]any{
		"Playlists": options,
	})
}

// merge combines two or more playlists into one live merged playlist in Plex,
// preserving every constituent playlist's independent external source in
// playlist_sources so future refreshes aggregate all of them, and removes
// the original separate playlists from Plex (and their local rows).
func (h *PlaylistsHandler) merge(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	_ = r.ParseForm()
	rawIDs := r.Form["id"]
	seenID := make(map[string]bool, len(rawIDs))
	sourceIDs := make([]string, 0, len(rawIDs))
	for _, id := range rawIDs {
		id = strings.TrimSpace(id)
		if id != "" && !seenID[id] {
			seenID[id] = true
			sourceIDs = append(sourceIDs, id)
		}
	}
	targetName := strings.TrimSpace(r.FormValue("targetName"))
	if len(sourceIDs) < 2 {
		http.Error(w, "Select at least two distinct playlists to merge.", http.StatusBadRequest)
		return
	}
	if targetName == "" {
		http.Error(w, "Give the merged playlist a name.", http.StatusBadRequest)
		return
	}
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server/library selected", http.StatusBadRequest)
		return
	}

	h.Queue.Enqueue(user.ID, "Merge playlists", notifications.TypeAction, func(notificationID string) error {
		seen := make(map[string]bool)
		var merged []string
		var collectedSources []db.PlaylistSource
		var origTracked []db.Playlist
		var origMissing []db.NewMissingTrack
		seenMissing := make(map[string]bool)

		allUserMissing, _ := db.GetUserMissingTracks(h.DB, user.ID)
		missingByPlaylist := make(map[int64][]db.MissingTrack)
		for _, m := range allUserMissing {
			missingByPlaylist[m.PlaylistID] = append(missingByPlaylist[m.PlaylistID], m)
		}

		for _, id := range sourceIDs {
			tracks, err := client.GetPlaylistTracks(id)
			if err != nil {
				return fmt.Errorf("failed to load tracks for %s: %w", id, err)
			}
			for _, t := range tracks {
				if t.RatingKey != "" && !seen[t.RatingKey] {
					seen[t.RatingKey] = true
					merged = append(merged, t.RatingKey)
				}
			}
			if tracked, err := db.GetPlaylistByPlexIDForServer(h.DB, user.ID, userServer.ServerClientID, id); err == nil && tracked != nil {
				origTracked = append(origTracked, *tracked)
				if existingSrcs, err := db.GetPlaylistSources(h.DB, tracked.ID); err == nil && len(existingSrcs) > 0 {
					collectedSources = append(collectedSources, existingSrcs...)
				} else if tracked.SourceURL.Valid && strings.TrimSpace(tracked.SourceURL.String) != "" {
					collectedSources = append(collectedSources, db.PlaylistSource{
						Source:    tracked.Source,
						SourceURL: tracked.SourceURL.String,
						Name:      tracked.Name,
					})
				}
				for _, m := range missingByPlaylist[tracked.ID] {
					key := strings.ToLower(m.Title) + "\x00" + strings.ToLower(m.Artist)
					if !seenMissing[key] {
						seenMissing[key] = true
						origMissing = append(origMissing, db.NewMissingTrack{
							Title: m.Title, Artist: m.Artist, Album: m.Album.String,
							Position: len(origMissing), Source: m.Source,
						})
					}
				}
			}
		}
		if len(merged) == 0 {
			return fmt.Errorf("the selected playlists have no tracks to merge")
		}
		machineID, err := client.GetMachineIdentifier()
		if err != nil {
			return err
		}
		trackURIs := make([]string, len(merged))
		for i, key := range merged {
			trackURIs[i] = client.BuildTrackURI(key, machineID)
		}
		libraryURI := client.BuildLibraryURI(userServer.LibraryID.String, machineID)
		created, err := client.CreatePlaylist(targetName, libraryURI, trackURIs)
		if err != nil {
			return err
		}

		playlistSource := "plex"
		if len(collectedSources) > 0 {
			playlistSource = "merged"
		}
		newRow, err := db.CreatePlaylistRowForServer(h.DB, user.ID, userServer.ServerClientID, created.RatingKey, targetName, playlistSource, "")
		if err != nil {
			return fmt.Errorf("created playlist in Plex but failed to save merged record: %w", err)
		}
		if len(collectedSources) > 0 {
			if err := db.ReplacePlaylistSources(h.DB, newRow.ID, collectedSources); err != nil {
				return fmt.Errorf("failed to save merged playlist sources: %w", err)
			}
		}
		if len(origMissing) > 0 {
			if err := db.AddMissingTracks(h.DB, user.ID, newRow.ID, origMissing); err != nil {
				slog.Warn("merge: failed to copy missing tracks to merged playlist", "error", err)
			}
		}

		// Remove the original separate playlists from Plex and clean up their local rows.
		for _, id := range sourceIDs {
			if id == created.RatingKey {
				continue
			}
			if err := client.DeletePlaylist(id); err != nil {
				slog.Warn("merge: failed to delete original playlist from Plex", "plexId", id, "error", err)
			}
		}
		for _, orig := range origTracked {
			if orig.ID == newRow.ID {
				continue
			}
			if err := db.DeletePlaylistRow(h.DB, orig.ID); err != nil {
				slog.Warn("merge: failed to delete original playlist row", "playlistId", orig.ID, "error", err)
			}
		}

		status, progress := notifications.StatusSuccess, 100
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{
			Status: &status, Progress: &progress,
			Detail: strPtr(fmt.Sprintf("Merged %d playlists (%d tracks) into %q", len(sourceIDs), len(merged), targetName)),
		})
		return nil
	})
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusAccepted)
}

func rowMatchesSource(row playlistRow, want string) bool {
	if row.Source == want {
		return true
	}
	for _, s := range row.Sources {
		if s.Source == want {
			return true
		}
	}
	return false
}

// detectSourceFromURL maps a pasted http(s) playlist URL to its source id
// using import.go's sourceHosts table. Returns "" if the URL is not http(s)
// or its host is unrecognized.
func detectSourceFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	for _, sh := range sourceHosts {
		if host == sh.host || strings.HasSuffix(host, "."+sh.host) {
			return sh.source
		}
	}
	return ""
}

func (h *PlaylistsHandler) sourcesForm(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	_, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil {
		http.Error(w, "no server selected", http.StatusBadRequest)
		return
	}
	pl, err := db.GetPlaylistByPlexIDForServer(h.DB, user.ID, userServer.ServerClientID, plexID)
	if err != nil || pl == nil {
		http.Error(w, "playlist not tracked", http.StatusNotFound)
		return
	}
	sources, err := db.GetPlaylistSources(h.DB, pl.ID)
	if err != nil {
		http.Error(w, "failed to load sources", http.StatusInternalServerError)
		return
	}
	h.Tmpl.RenderPartial(w, "partials/manage_sources_modal.html", map[string]any{
		"Playlist": pl,
		"Sources":  sources,
	})
}

func (h *PlaylistsHandler) addSource(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	_ = r.ParseForm()
	sourceURL := strings.TrimSpace(r.FormValue("sourceUrl"))
	sourceName := strings.TrimSpace(r.FormValue("name"))
	if sourceURL == "" {
		http.Error(w, "Paste a source playlist URL.", http.StatusBadRequest)
		return
	}
	detected := detectSourceFromURL(sourceURL)
	if detected == "" {
		http.Error(w, "Unsupported playlist URL.", http.StatusBadRequest)
		return
	}
	_, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil {
		http.Error(w, "no server selected", http.StatusBadRequest)
		return
	}
	pl, err := db.GetPlaylistByPlexIDForServer(h.DB, user.ID, userServer.ServerClientID, plexID)
	if err != nil || pl == nil {
		http.Error(w, "playlist not tracked", http.StatusNotFound)
		return
	}
	existing, err := db.GetPlaylistSources(h.DB, pl.ID)
	if err != nil {
		http.Error(w, "failed to load sources", http.StatusInternalServerError)
		return
	}
	// If this playlist was a single-source playlist, seed playlist_sources with
	// its original source first so both sources are preserved.
	if len(existing) == 0 && pl.SourceURL.Valid && strings.TrimSpace(pl.SourceURL.String) != "" && pl.Source != "merged" {
		if _, err := db.AddPlaylistSource(h.DB, pl.ID, pl.Source, pl.SourceURL.String, pl.Name); err != nil {
			http.Error(w, "failed to preserve existing source", http.StatusInternalServerError)
			return
		}
	}
	if _, err := db.AddPlaylistSource(h.DB, pl.ID, detected, sourceURL, sourceName); err != nil {
		http.Error(w, "failed to add source", http.StatusInternalServerError)
		return
	}
	if pl.Source != "merged" {
		_ = db.UpdatePlaylistSource(h.DB, pl.ID, "merged", "")
	}
	h.sourcesForm(w, r)
}

func (h *PlaylistsHandler) deleteSource(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	sourceID, err := strconv.ParseInt(chi.URLParam(r, "sourceId"), 10, 64)
	if err != nil {
		http.Error(w, "invalid source id", http.StatusBadRequest)
		return
	}
	_, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil {
		http.Error(w, "no server selected", http.StatusBadRequest)
		return
	}
	pl, err := db.GetPlaylistByPlexIDForServer(h.DB, user.ID, userServer.ServerClientID, plexID)
	if err != nil || pl == nil {
		http.Error(w, "playlist not tracked", http.StatusNotFound)
		return
	}
	if err := db.DeletePlaylistSource(h.DB, pl.ID, sourceID); err != nil {
		http.Error(w, "failed to remove source", http.StatusInternalServerError)
		return
	}
	remaining, _ := db.GetPlaylistSources(h.DB, pl.ID)
	if pl.Source == "merged" {
		if len(remaining) == 1 {
			_ = db.UpdatePlaylistSource(h.DB, pl.ID, remaining[0].Source, remaining[0].SourceURL)
			_ = db.DeletePlaylistSource(h.DB, pl.ID, remaining[0].ID)
		} else if len(remaining) == 0 {
			_ = db.UpdatePlaylistSource(h.DB, pl.ID, "plex", "")
		}
	}
	h.sourcesForm(w, r)
}

func parseSmartPlaylistForm(r *http.Request) plex.SmartPlaylistSpec {
	_ = r.ParseForm()
	if raw := strings.TrimSpace(r.FormValue("specJSON")); raw != "" {
		var spec plex.SmartPlaylistSpec
		if err := json.Unmarshal([]byte(raw), &spec); err == nil {
			if t := strings.TrimSpace(r.FormValue("title")); t != "" {
				spec.Title = t
			}
			return spec
		}
	}
	fields := r.Form["ruleField"]
	ops := r.Form["ruleOp"]
	vals := r.Form["ruleValue"]
	n := max(len(fields), len(ops), len(vals))
	rules := make([]plex.SmartRule, 0, n)
	for i := 0; i < n; i++ {
		var f, o, v string
		if i < len(fields) {
			f = fields[i]
		}
		if i < len(ops) {
			o = ops[i]
		}
		if i < len(vals) {
			v = vals[i]
		}
		rules = append(rules, plex.SmartRule{Field: f, Op: o, Value: v})
	}
	limit, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("limit")))
	return plex.SmartPlaylistSpec{
		Title:     strings.TrimSpace(r.FormValue("title")),
		MatchMode: strings.TrimSpace(r.FormValue("matchMode")),
		Sort:      strings.TrimSpace(r.FormValue("sort")),
		Limit:     limit,
		Rules:     rules,
	}
}

func (h *PlaylistsHandler) smartPlaylistPage(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil {
		slog.Error("smart playlist page: failed to load server", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var genres, moods, countries, collections []string
	hasServer := userServer != nil && userServer.LibraryID.Valid
	if hasServer && client != nil {
		libID := userServer.LibraryID.String
		genres, _ = client.GetLibraryFacet(libID, "genre")
		moods, _ = client.GetLibraryFacet(libID, "mood")
		countries, _ = client.GetLibraryFacet(libID, "country")
		collections, _ = client.GetLibraryFacet(libID, "collection")
	}
	h.Tmpl.RenderPage(w, r, "smart_playlist", map[string]any{
		"PageTitle":   "Smart Playlist Builder",
		"HasServer":   hasServer,
		"Genres":      genres,
		"Moods":       moods,
		"Countries":   countries,
		"Collections": collections,
	})
}

func (h *PlaylistsHandler) smartPlaylistForm(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	_, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server/library selected", http.StatusBadRequest)
		return
	}
	h.Tmpl.RenderPartial(w, "partials/smart_playlist_modal.html", nil)
}

func (h *PlaylistsHandler) previewSmartPlaylist(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server/library selected", http.StatusBadRequest)
		return
	}
	spec := parseSmartPlaylistForm(r)
	total, tracks, err := client.PreviewSmartPlaylist(userServer.LibraryID.String, spec)
	if err != nil {
		h.Tmpl.RenderPartial(w, "partials/smart_playlist_preview.html", map[string]any{
			"Error": err.Error(),
		})
		return
	}
	h.Tmpl.RenderPartial(w, "partials/smart_playlist_preview.html", map[string]any{
		"Total":  total,
		"Tracks": tracks,
	})
}

func (h *PlaylistsHandler) createSmartPlaylist(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server/library selected", http.StatusBadRequest)
		return
	}
	spec := parseSmartPlaylistForm(r)
	if spec.Title == "" {
		http.Error(w, "Give the smart playlist a name.", http.StatusBadRequest)
		return
	}
	if _, err := plex.BuildSmartPlaylistPath(userServer.LibraryID.String, spec); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	machineID, err := client.GetMachineIdentifier()
	if err != nil {
		slog.Error("smart playlist: failed to get machine identifier", "error", err)
		http.Error(w, "couldn't reach your Plex server", http.StatusBadGateway)
		return
	}
	created, err := client.CreateSmartPlaylist(userServer.LibraryID.String, machineID, spec)
	if err != nil {
		slog.Error("smart playlist: failed to create in Plex", "error", err)
		http.Error(w, "failed to create smart playlist: "+err.Error(), http.StatusBadGateway)
		return
	}
	if h.Notifications != nil {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Smart playlist created",
			fmt.Sprintf("%q is now live in Plex and Plexamp", created.Title), notifications.StatusSuccess, nil)
	}
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

func (h *PlaylistsHandler) editSmartPlaylistPage(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server/library selected", http.StatusBadRequest)
		return
	}
	pl, err := client.GetPlaylist(plexID)
	if err != nil || pl == nil {
		http.Error(w, "smart playlist not found", http.StatusNotFound)
		return
	}
	spec, _ := plex.ParseSmartPlaylistContent(pl.Content)
	spec.Title = cleanPlaylistName(pl.Title)
	specBytes, _ := json.Marshal(spec)

	libID := userServer.LibraryID.String
	genres, _ := client.GetLibraryFacet(libID, "genre")
	moods, _ := client.GetLibraryFacet(libID, "mood")
	countries, _ := client.GetLibraryFacet(libID, "country")
	collections, _ := client.GetLibraryFacet(libID, "collection")

	h.Tmpl.RenderPage(w, r, "smart_playlist", map[string]any{
		"PageTitle":       "Edit Smart Playlist",
		"HasServer":       true,
		"EditPlexID":      pl.RatingKey,
		"InitialTitle":    spec.Title,
		"InitialSpecJSON": string(specBytes),
		"Genres":          genres,
		"Moods":           moods,
		"Countries":       countries,
		"Collections":     collections,
	})
}

func (h *PlaylistsHandler) updateSmartPlaylist(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server/library selected", http.StatusBadRequest)
		return
	}
	spec := parseSmartPlaylistForm(r)
	if spec.Title == "" {
		http.Error(w, "Give the smart playlist a name.", http.StatusBadRequest)
		return
	}
	if _, err := plex.BuildSmartPlaylistPath(userServer.LibraryID.String, spec); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	machineID, err := client.GetMachineIdentifier()
	if err != nil {
		slog.Error("smart playlist update: failed to get machine identifier", "error", err)
		http.Error(w, "couldn't reach your Plex server", http.StatusBadGateway)
		return
	}
	updated, err := client.UpdateSmartPlaylist(plexID, userServer.LibraryID.String, machineID, spec)
	if err != nil {
		slog.Error("smart playlist update: failed in Plex", "plexId", plexID, "error", err)
		http.Error(w, "failed to update smart playlist: "+err.Error(), http.StatusBadGateway)
		return
	}
	if h.Notifications != nil {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Smart playlist updated",
			fmt.Sprintf("%q rules updated in Plex and Plexamp", updated.Title), notifications.StatusSuccess, nil)
	}
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

func (h *PlaylistsHandler) suggestSmartValues(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
		return
	}
	field := strings.TrimSpace(r.URL.Query().Get("field"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	vals, err := client.SuggestSmartValues(userServer.LibraryID.String, field, q, 12)
	if err != nil || vals == nil {
		vals = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(vals)
}

func strPtr(s string) *string { return &s }

// applyTrackOrder rewrites a playlist's order to match ordered, by moving
// each track after the one before it - shared by shuffle and sort so there
// is one description of how a reorder
// is performed.
//
// ponytail: Plex's playlist API has no batch-reorder endpoint, so this is
// O(n) sequential MovePlaylistItem calls - fine for typical playlist sizes,
// but slow (and non-atomic - a mid-run failure leaves a partial reorder) for
// very large ones. Revisit if Plex ever adds a bulk-reorder endpoint.
func applyTrackOrder(client *plex.Client, plexID string, ordered []plex.Track) error {
	afterID := "0"
	for _, t := range ordered {
		itemID := strconv.Itoa(t.PlaylistItemID)
		if err := client.MovePlaylistItem(plexID, itemID, afterID); err != nil {
			return err
		}
		afterID = itemID
	}
	return nil
}

// touchTrackedPlaylist bumps a tracked playlist's updated_at after an
// in-place reorder/dedupe - a no-op if this playlist was never
// imported/tracked through Playlist Lab (an untracked Plex playlist has
// nothing to bump).
func touchTrackedPlaylist(sqlDB *sql.DB, userID int64, serverClientID, plexID string) {
	tracked, err := db.GetPlaylistByPlexIDForServer(sqlDB, userID, serverClientID, plexID)
	if err != nil || tracked == nil {
		return
	}
	if err := db.TouchPlaylist(sqlDB, tracked.ID); err != nil {
		slog.Warn("failed to touch playlist after reorder", "error", err, "playlistId", tracked.ID)
	}
}

// shuffle randomizes a playlist's track order in place. Runs through the
// action queue since a full
// sequential reorder (see applyTrackOrder) can take a while.
func (h *PlaylistsHandler) shuffle(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}

	h.Queue.Enqueue(user.ID, "Shuffle playlist", notifications.TypeAction, func(notificationID string) error {
		tracks, err := client.GetPlaylistTracks(plexID)
		if err != nil {
			return err
		}
		shuffled := onlyRealItems(tracks)
		rand.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if err := applyTrackOrder(client, plexID, shuffled); err != nil {
			return err
		}
		touchTrackedPlaylist(h.DB, user.ID, userServer.ServerClientID, plexID)
		status := notifications.StatusSuccess
		detail := fmt.Sprintf("Shuffled %d tracks", len(shuffled))
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Detail: &detail})
		return nil
	})
	// 202 Accepted, with the notifications fragment rendered
	// immediately into the body - same as every other action-queue trigger
	// (missing.go's deemixAll, retry, etc.) - rather than an empty response.
	// This is what actually swaps into #notifications first, before the SSE
	// stream catches up with the same content a moment later; an empty body
	// would blank the bell out to nothing the instant the request completes,
	// since the button's hx-target="#notifications" hx-swap="innerHTML" has
	// nothing else to put there.
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusAccepted)
}

// onlyRealItems filters out entries with no PlaylistItemID: a smart
// (dynamically-generated) playlist's items have none and can't be
// reordered/removed individually, so they're dropped before
// shuffling/sorting/deduping.
func onlyRealItems(tracks []plex.Track) []plex.Track {
	out := make([]plex.Track, 0, len(tracks))
	for _, t := range tracks {
		if t.PlaylistItemID != 0 {
			out = append(out, t)
		}
	}
	return out
}

// sortKeys are the fields a playlist can be sorted on, and how to read each
// one off a Track. Values are returned as `any` (string or int64) so
// sortTracks's comparator can dispatch on type.
var sortKeys = map[string]func(plex.Track) any{
	"title":    func(t plex.Track) any { return t.Title },
	"artist":   func(t plex.Track) any { return cmp.Or(t.GrandparentTitle, t.OriginalTitle) },
	"album":    func(t plex.Track) any { return t.ParentTitle },
	"year":     func(t plex.Track) any { return int64(t.Year) },
	"duration": func(t plex.Track) any { return t.Duration },
}

// sortTracks reorders a playlist by one of sortKeys. Form fields: by,
// direction ("asc"/"desc", default asc).
func (h *PlaylistsHandler) sortTracks(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	_ = r.ParseForm()
	by := r.FormValue("by")
	readKey, ok := sortKeys[by]
	if !ok {
		names := make([]string, 0, len(sortKeys))
		for k := range sortKeys {
			names = append(names, k)
		}
		sort.Strings(names)
		http.Error(w, "by must be one of: "+strings.Join(names, ", "), http.StatusBadRequest)
		return
	}
	descending := r.FormValue("direction") == "desc"

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}

	h.Queue.Enqueue(user.ID, "Sort playlist", notifications.TypeAction, func(notificationID string) error {
		tracks, err := client.GetPlaylistTracks(plexID)
		if err != nil {
			return err
		}
		sorted := onlyRealItems(tracks)
		sort.SliceStable(sorted, func(i, j int) bool {
			left, right := readKey(sorted[i]), readKey(sorted[j])
			if descending {
				left, right = right, left
			}
			if ls, ok := left.(string); ok {
				return strings.ToLower(ls) < strings.ToLower(right.(string))
			}
			return left.(int64) < right.(int64)
		})
		if err := applyTrackOrder(client, plexID, sorted); err != nil {
			return err
		}
		touchTrackedPlaylist(h.DB, user.ID, userServer.ServerClientID, plexID)
		status := notifications.StatusSuccess
		detail := fmt.Sprintf("Sorted %d tracks by %s", len(sorted), by)
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Detail: &detail})
		return nil
	})
	// 202 Accepted, with the notifications fragment rendered
	// immediately into the body - same as every other action-queue trigger
	// (missing.go's deemixAll, retry, etc.) - rather than an empty response.
	// This is what actually swaps into #notifications first, before the SSE
	// stream catches up with the same content a moment later; an empty body
	// would blank the bell out to nothing the instant the request completes,
	// since the button's hx-target="#notifications" hx-swap="innerHTML" has
	// nothing else to put there.
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusAccepted)
}

// dedupe removes repeated tracks, keeping the first occurrence of each so the
// playlist's order is otherwise
// untouched. Duplicates are judged by Plex ratingKey (the same track added
// twice), not by title, so two genuinely different recordings of a song are
// both kept.
func (h *PlaylistsHandler) dedupe(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}

	h.Queue.Enqueue(user.ID, "Remove duplicates", notifications.TypeAction, func(notificationID string) error {
		tracks, err := client.GetPlaylistTracks(plexID)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		var duplicateItemIDs []string
		for _, t := range tracks {
			if t.PlaylistItemID == 0 || t.RatingKey == "" {
				continue
			}
			if seen[t.RatingKey] {
				duplicateItemIDs = append(duplicateItemIDs, strconv.Itoa(t.PlaylistItemID))
				continue
			}
			seen[t.RatingKey] = true
		}
		if len(duplicateItemIDs) > 0 {
			if err := client.RemoveMultipleFromPlaylist(plexID, duplicateItemIDs); err != nil {
				return err
			}
		}
		touchTrackedPlaylist(h.DB, user.ID, userServer.ServerClientID, plexID)
		status := notifications.StatusSuccess
		detail := fmt.Sprintf("Removed %d duplicate(s)", len(duplicateItemIDs))
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Detail: &detail})
		return nil
	})
	// 202 Accepted, with the notifications fragment rendered
	// immediately into the body - same as every other action-queue trigger
	// (missing.go's deemixAll, retry, etc.) - rather than an empty response.
	// This is what actually swaps into #notifications first, before the SSE
	// stream catches up with the same content a moment later; an empty body
	// would blank the bell out to nothing the instant the request completes,
	// since the button's hx-target="#notifications" hx-swap="innerHTML" has
	// nothing else to put there.
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusAccepted)
}

// split copies a chosen set of tracks (by ratingKey, form field "trackId",
// repeatable) into a brand-new playlist named by the "name" form field. The
// original is untouched - "split" here means "peel a subset off into its
// own playlist" (one new playlist from the current selection), not a
// multi-group operation.
func (h *PlaylistsHandler) split(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	trackIDs := r.Form["trackId"]
	if name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if len(trackIDs) == 0 {
		http.Error(w, "select at least one track to split off", http.StatusBadRequest)
		return
	}

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server/library selected", http.StatusBadRequest)
		return
	}

	h.Queue.Enqueue(user.ID, "Split playlist", notifications.TypeAction, func(notificationID string) error {
		machineID, err := client.GetMachineIdentifier()
		if err != nil {
			return err
		}
		trackURIs := make([]string, len(trackIDs))
		for i, key := range trackIDs {
			trackURIs[i] = client.BuildTrackURI(key, machineID)
		}
		libraryURI := client.BuildLibraryURI(userServer.LibraryID.String, machineID)
		if _, err := client.CreatePlaylist(name, libraryURI, trackURIs); err != nil {
			return err
		}
		status := notifications.StatusSuccess
		detail := fmt.Sprintf("Split %d track(s) into %q", len(trackURIs), name)
		h.Notifications.Update(user.ID, notificationID, notifications.Patch{Status: &status, Detail: &detail})
		return nil
	})
	// 202 Accepted, with the notifications fragment rendered
	// immediately into the body - same as every other action-queue trigger
	// (missing.go's deemixAll, retry, etc.) - rather than an empty response.
	// This is what actually swaps into #notifications first, before the SSE
	// stream catches up with the same content a moment later; an empty body
	// would blank the bell out to nothing the instant the request completes,
	// since the button's hx-target="#notifications" hx-swap="innerHTML" has
	// nothing else to put there.
	renderNotifications(w, h.Tmpl, h.Notifications, user.ID, http.StatusAccepted)
}

// rename renames a playlist in Plex itself (not just this app's own record
// of it) so the new name shows up in every real Plex client too.
// Synchronous, not queued - a single rename call is fast enough.
func (h *PlaylistsHandler) rename(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		http.Error(w, "name cannot be empty", http.StatusBadRequest)
		return
	}

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	if err := client.RenamePlaylist(plexID, name); err != nil {
		slog.Error("rename: failed to rename playlist in Plex", "error", err)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Rename playlist", err.Error(), notifications.StatusError, nil)
		http.Error(w, "Failed to rename playlist", http.StatusBadGateway)
		return
	}
	if tracked, err := db.GetPlaylistByPlexIDForServer(h.DB, user.ID, userServer.ServerClientID, plexID); err == nil && tracked != nil {
		if err := db.RenamePlaylistRow(h.DB, tracked.ID, name); err != nil {
			slog.Warn("rename: failed to update tracked playlist row", "error", err)
		}
	}
	h.Notifications.Add(user.ID, notifications.TypeAction, "Rename playlist", name, notifications.StatusSuccess, nil)
	// Back to this same playlist's editor, not home - the user is mid-edit,
	// not done with it just because they renamed it.
	w.Header().Set("HX-Redirect", "/playlists/"+url.PathEscape(plexID))
	w.WriteHeader(http.StatusOK)
}

// maxCoverUploadSize caps a cover image upload at 5MB.
const maxCoverUploadSize = 5 << 20

// uploadCover uploads a local image file as a playlist's poster.
// Synchronous, not queued - a single-file upload is fast enough.
func (h *PlaylistsHandler) uploadCover(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")

	if err := parseLimitedMultipart(w, r, maxCoverUploadSize); err != nil {
		http.Error(w, "cover image too large (max 5MB)", http.StatusRequestEntityTooLarge)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, _, err := r.FormFile("cover")
	if err != nil {
		http.Error(w, "No file uploaded", http.StatusBadRequest)
		return
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxCoverUploadSize+1))
	if err != nil {
		http.Error(w, "failed to read uploaded file", http.StatusInternalServerError)
		return
	}
	if len(body) > maxCoverUploadSize {
		http.Error(w, "cover image too large (max 5MB)", http.StatusRequestEntityTooLarge)
		return
	}
	contentType := plex.RasterContentType(body)
	if contentType == "" {
		http.Error(w, "cover image must be a PNG, JPEG, GIF, or WebP file", http.StatusBadRequest)
		return
	}

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil {
		http.Error(w, "No server configured", http.StatusBadRequest)
		return
	}
	if err := client.UploadPlaylistPosterBytes(plexID, body, contentType); err != nil {
		slog.Error("failed to upload playlist cover", "error", err, "playlistId", plexID)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Upload playlist cover", err.Error(), notifications.StatusError, nil)
		http.Error(w, "Failed to upload cover", http.StatusBadGateway)
		return
	}
	h.Notifications.Add(user.ID, notifications.TypeAction, "Upload playlist cover", "Uploaded", notifications.StatusSuccess, nil)
	// Back to this same playlist's editor, not home - same reasoning as
	// rename above.
	w.Header().Set("HX-Redirect", "/playlists/"+url.PathEscape(plexID))
	w.WriteHeader(http.StatusOK)
}

// searchTracks backs the editor page's "search your
// library for a track to add" box, backed by the same
// plex.Client.SearchTrack every other search path in this app already
// uses. Renders a partial (checkboxes + an Add form) rather than JSON,
// since this whole app is server-rendered HTML.
func (h *PlaylistsHandler) searchTracks(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		h.Tmpl.RenderPartial(w, "partials/track_search_results.html", map[string]any{"PlexID": plexID})
		return
	}

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	tracks, err := client.SearchTrack(q, userServer.LibraryID.String, "", "")
	if err != nil {
		slog.Error("track search failed", "error", err, "query", q)
		http.Error(w, "search failed", http.StatusBadGateway)
		return
	}
	// Same 20-result cap as GET /api/search/tracks (the more targeted of
	// the two v2 search endpoints - this box searches by a single combined
	// query, matching what the editor's search field actually sends, not
	// GET /api/search's separate artist/track/album fields, which no
	// caller in this app used with more than one of those at once anyway).
	if len(tracks) > 20 {
		tracks = tracks[:20]
	}

	h.Tmpl.RenderPartial(w, "partials/track_search_results.html", map[string]any{
		"PlexID": plexID, "Query": q, "Results": toTrackRows(tracks),
	})
}

// addTracks adds the tracks checked in
// the search results (by ratingKey) to this playlist.
func (h *PlaylistsHandler) addTracks(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	_ = r.ParseForm()
	trackIDs := r.Form["trackId"]
	if len(trackIDs) == 0 {
		http.Error(w, "select at least one track to add", http.StatusBadRequest)
		return
	}

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	machineID, err := client.GetMachineIdentifier()
	if err != nil {
		http.Error(w, "Failed to reach Plex server", http.StatusBadGateway)
		return
	}
	trackURIs := make([]string, len(trackIDs))
	for i, key := range trackIDs {
		trackURIs[i] = client.BuildTrackURI(key, machineID)
	}
	if err := client.AddToPlaylist(plexID, trackURIs); err != nil {
		slog.Error("failed to add tracks to playlist", "error", err, "playlistId", plexID)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Add tracks", err.Error(), notifications.StatusError, nil)
		http.Error(w, "Failed to add tracks", http.StatusBadGateway)
		return
	}
	touchTrackedPlaylist(h.DB, user.ID, userServer.ServerClientID, plexID)
	h.Notifications.Add(user.ID, notifications.TypeAction, "Add tracks", fmt.Sprintf("Added %d track(s)", len(trackIDs)), notifications.StatusSuccess, nil)
	w.Header().Set("HX-Redirect", "/playlists/"+url.PathEscape(plexID))
	w.WriteHeader(http.StatusOK)
}

// shareForm renders the "share with another Playlist Lab user" picker:
// every other user on this server who has a Plex server of their own
// configured, since sharing works by copying the playlist into their
// account.
func (h *PlaylistsHandler) shareForm(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	users, err := db.GetAllUsers(h.DB)
	if err != nil {
		http.Error(w, "failed to load users", http.StatusInternalServerError)
		return
	}
	var targets []db.AdminUserRow
	for _, u := range users {
		if u.ID != user.ID && u.IsEnabled && u.HasServer {
			targets = append(targets, u)
		}
	}
	h.Tmpl.RenderPartial(w, "partials/share_form.html", map[string]any{
		"PlexID": plexID, "Targets": targets,
	})
}

// share copies the playlist's current tracks into the
// target user's own Plex account, then records the share so it shows up in
// their "Shared With Me" list.
func (h *PlaylistsHandler) share(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	plexID := chi.URLParam(r, "plexId")
	targetUserID, err := strconv.ParseInt(r.FormValue("targetUserId"), 10, 64)
	if err != nil {
		http.Error(w, "invalid target user", http.StatusBadRequest)
		return
	}
	targetUser, err := db.GetUserByID(h.DB, targetUserID)
	if err != nil || targetUser == nil || !targetUser.IsEnabled {
		http.Error(w, "target user not found", http.StatusBadRequest)
		return
	}
	targetServer, err := db.GetUserMusicServer(h.DB, targetUserID)
	if err != nil || targetServer == nil || !targetServer.LibraryID.Valid {
		http.Error(w, "target user has no library selected", http.StatusBadRequest)
		return
	}

	client, userServer, err := musicClient(h.DB, h.PlexAuth.ClientID, user)
	if err != nil || userServer == nil || !userServer.LibraryID.Valid {
		http.Error(w, "no server or library selected", http.StatusBadRequest)
		return
	}
	tracks, err := client.GetPlaylistTracks(plexID)
	if err != nil || len(tracks) == 0 {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Share playlist", "Cannot share an empty or unreachable playlist", notifications.StatusError, nil)
		http.Error(w, "cannot share an empty or unreachable playlist", http.StatusBadGateway)
		return
	}
	playlists, err := client.GetPlaylists()
	if err != nil {
		h.Notifications.Add(user.ID, notifications.TypeAction, "Share playlist", "Failed to load playlists", notifications.StatusError, nil)
		http.Error(w, "failed to load playlists", http.StatusBadGateway)
		return
	}
	var name string
	for _, p := range playlists {
		if p.RatingKey == plexID {
			name = p.Title
			break
		}
	}
	if name == "" {
		http.Error(w, "playlist not found", http.StatusNotFound)
		return
	}

	targetToken := plex.ResolveToken(targetUser.PlexToken, targetServer.AccessToken.String)
	targetClient := plex.NewClient(targetServer.ServerURL, targetToken, h.PlexAuth.ClientID, "Playlist Lab")
	targetMachineID, err := targetClient.GetMachineIdentifier()
	if err != nil {
		http.Error(w, "failed to reach target server", http.StatusBadGateway)
		return
	}
	trackURIs := make([]string, len(tracks))
	for i, t := range tracks {
		trackURIs[i] = targetClient.BuildTrackURI(t.RatingKey, targetMachineID)
	}
	libraryURI := targetClient.BuildLibraryURI(targetServer.LibraryID.String, targetMachineID)
	newPlaylist, err := targetClient.CreatePlaylist(name, libraryURI, trackURIs)
	if err != nil {
		slog.Error("share: failed to create playlist for target user", "error", err)
		h.Notifications.Add(user.ID, notifications.TypeAction, "Share playlist", "Failed to create playlist for "+targetUser.PlexUsername, notifications.StatusError, nil)
		http.Error(w, "failed to create playlist for target user", http.StatusBadGateway)
		return
	}
	if _, err := db.CreatePlaylistRowForServer(h.DB, targetUserID, targetServer.ServerClientID, newPlaylist.RatingKey, name, "shared", ""); err != nil {
		slog.Warn("share: failed to track new playlist row", "error", err)
	}

	sourceRow, err := db.GetPlaylistByPlexIDForServer(h.DB, user.ID, userServer.ServerClientID, plexID)
	if err != nil || sourceRow == nil {
		sourceRow, err = db.CreatePlaylistRowForServer(h.DB, user.ID, userServer.ServerClientID, plexID, name, "plex", "")
		if err != nil {
			slog.Error("share: failed to record source playlist row", "error", err)
			h.Notifications.Add(user.ID, notifications.TypeAction, "Share playlist", "Shared, but failed to record the share", notifications.StatusError, nil)
			http.Error(w, "shared, but failed to record the share", http.StatusInternalServerError)
			return
		}
	}
	if err := db.RecordPlaylistShare(h.DB, sourceRow.ID, user.ID, targetUserID, newPlaylist.RatingKey, name); err != nil {
		slog.Error("share: failed to record share", "error", err)
	}
	h.Notifications.Add(user.ID, notifications.TypeAction, "Share playlist", fmt.Sprintf("Shared %q with %s", name, targetUser.PlexUsername), notifications.StatusSuccess, nil)
	h.Tmpl.RenderPartial(w, "partials/share_result.html", map[string]any{
		"PlaylistName": name, "TrackCount": len(tracks),
	})
}

// sharedWithMe renders the header's "Shared With Me" panel.
func (h *PlaylistsHandler) sharedWithMe(w http.ResponseWriter, r *http.Request) {
	user := auth.CurrentUser(r)
	shared, err := db.GetPlaylistsSharedWithUser(h.DB, user.ID)
	if err != nil {
		http.Error(w, "failed to load shared playlists", http.StatusInternalServerError)
		return
	}
	h.Tmpl.RenderPartial(w, "partials/shared_with_me.html", map[string]any{"Shared": shared})
}
