// Package lidarr is a client for Lidarr plus the server-side tracking loop
// that reconciles Lidarr imports back into Plex playlists via webhook callbacks
// (immediate) and a 24-hour periodic fallback sweep.
package lidarr

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/matching"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

type Config struct {
	URL            string
	APIKey         string
	IntegrationKey string
}

type Service struct {
	cfg           Config
	cfgMu         sync.Mutex
	db            *sql.DB
	notifications *notifications.Store
	http          *http.Client

	waitersMu sync.Mutex
	waiters   map[int64]chan []string

	scanMu       sync.Mutex
	pendingScans map[[2]string]bool

	pendingWG sync.WaitGroup

	// Overridable timings for unit tests.
	scanDebounce       time.Duration
	webhookPollWait    time.Duration
	webhookMaxAttempts int
	initialMaxAttempts int
	initialPollWait    time.Duration
	pendingMaxAge      time.Duration
}

func New(cfg Config, sqlDB *sql.DB, notifStore *notifications.Store) *Service {
	return &Service{
		cfg:                cfg,
		db:                 sqlDB,
		notifications:      notifStore,
		http:               &http.Client{Timeout: 15 * time.Second},
		waiters:            map[int64]chan []string{},
		pendingScans:       map[[2]string]bool{},
		scanDebounce:       3 * time.Second,
		webhookPollWait:    10 * time.Second,
		webhookMaxAttempts: 6,
		initialMaxAttempts: 10,
		initialPollWait:    30 * time.Second,
		pendingMaxAge:      24 * time.Hour,
	}
}

// SetConfig updates the Lidarr URL/API key from the admin settings page.
func (s *Service) SetConfig(rawURL, apiKey string) {
	s.cfgMu.Lock()
	s.cfg.URL = strings.TrimSuffix(strings.TrimSpace(rawURL), "/")
	s.cfg.APIKey = strings.TrimSpace(apiKey)
	s.cfgMu.Unlock()
}

// SetIntegrationKey updates the shared key used to authenticate inbound Lidarr
// webhooks and Lidarr plugin API requests.
func (s *Service) SetIntegrationKey(key string) {
	s.cfgMu.Lock()
	s.cfg.IntegrationKey = strings.TrimSpace(key)
	s.cfgMu.Unlock()
}

// GetIntegrationKey returns the active inbound Lidarr integration API key.
func (s *Service) GetIntegrationKey() string {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	return s.cfg.IntegrationKey
}

// GetConfig returns the currently configured Lidarr settings.
func (s *Service) GetConfig() Config {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	return s.cfg
}

func (s *Service) do(method, path string, query url.Values, body any, out any) error {
	cfg := s.GetConfig()
	if cfg.URL == "" || cfg.APIKey == "" {
		return fmt.Errorf("Lidarr is not configured - set LIDARR_URL and LIDARR_API_KEY")
	}
	full := strings.TrimSuffix(cfg.URL, "/") + "/api/v1" + path
	if query != nil {
		full += "?" + query.Encode()
	}
	var reader *strings.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = strings.NewReader(string(b))
	} else {
		reader = strings.NewReader("")
	}
	req, err := http.NewRequest(method, full, reader)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("Lidarr request failed: status %d", resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

type ArtistLookup struct {
	ArtistName      string `json:"artistName"`
	ForeignArtistID string `json:"foreignArtistId"`
	// ID is only present/non-zero if this artist is already added to Lidarr.
	ID int `json:"id"`
}

// FindArtist searches MusicBrainz (via Lidarr's own lookup proxy) for an
// artist by name - the same source Lidarr's "Add New Artist" UI search uses.
func (s *Service) FindArtist(name string) (*ArtistLookup, error) {
	var results []ArtistLookup
	if err := s.do(http.MethodGet, "/artist/lookup", url.Values{"term": {name}}, nil, &results); err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, nil
	}
	return &results[0], nil
}

// AddAndMonitorArtist adds and monitors an artist found via FindArtist, or
// returns the existing Lidarr artist id if it's already there.
func (s *Service) AddAndMonitorArtist(lookup ArtistLookup) (int, error) {
	if lookup.ID != 0 {
		return lookup.ID, nil
	}

	// ponytail: uses whichever root folder / quality profile / metadata
	// profile Lidarr lists first - this app has no per-artist configuration
	// UI for them. Fine for a single-root-folder/single-profile Lidarr
	// setup (the common case); add a settings picker if that stops being true.
	var rootFolders []struct {
		Path string `json:"path"`
	}
	if err := s.do(http.MethodGet, "/rootfolder", nil, nil, &rootFolders); err != nil {
		return 0, err
	}
	if len(rootFolders) == 0 {
		return 0, fmt.Errorf("Lidarr has no root folder configured")
	}
	var qualityProfiles []struct {
		ID int `json:"id"`
	}
	if err := s.do(http.MethodGet, "/qualityprofile", nil, nil, &qualityProfiles); err != nil {
		return 0, err
	}
	if len(qualityProfiles) == 0 {
		return 0, fmt.Errorf("Lidarr has no quality profile configured")
	}
	var metadataProfiles []struct {
		ID int `json:"id"`
	}
	if err := s.do(http.MethodGet, "/metadataprofile", nil, nil, &metadataProfiles); err != nil {
		return 0, err
	}
	if len(metadataProfiles) == 0 {
		return 0, fmt.Errorf("Lidarr has no metadata profile configured")
	}

	payload := map[string]any{
		"artistName":        lookup.ArtistName,
		"foreignArtistId":   lookup.ForeignArtistID,
		"qualityProfileId":  qualityProfiles[0].ID,
		"metadataProfileId": metadataProfiles[0].ID,
		"rootFolderPath":    rootFolders[0].Path,
		"monitored":         true,
		"addOptions":        map[string]any{"monitor": "all", "searchForMissingAlbums": false},
	}
	var created struct {
		ID int `json:"id"`
	}
	if err := s.do(http.MethodPost, "/artist", nil, payload, &created); err != nil {
		return 0, err
	}
	return created.ID, nil
}

type Album struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

// FindAlbumForArtist finds an already-monitored album by title (loose
// match), so a search can target just that album instead of the artist's
// whole discography.
func (s *Service) FindAlbumForArtist(artistID int, albumTitle string) (*Album, error) {
	normalize := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	target := normalize(albumTitle)
	if target == "" {
		return nil, nil
	}
	var albums []Album
	q := url.Values{"artistId": {fmt.Sprintf("%d", artistID)}}
	if err := s.do(http.MethodGet, "/album", q, nil, &albums); err != nil {
		return nil, err
	}
	for _, a := range albums {
		if normalize(a.Title) == target {
			return &a, nil
		}
	}
	for _, a := range albums {
		if strings.Contains(normalize(a.Title), target) {
			return &a, nil
		}
	}
	return nil, nil
}

// TriggerSearch triggers an AlbumSearch (if an album was resolved) or a
// broader ArtistSearch across Lidarr's configured indexers, returning the
// command id to poll.
func (s *Service) TriggerSearch(artistID int, albumID int) (int, error) {
	var payload map[string]any
	if albumID != 0 {
		payload = map[string]any{"name": "AlbumSearch", "albumIds": []int{albumID}}
	} else {
		payload = map[string]any{"name": "ArtistSearch", "artistId": artistID}
	}
	var created struct {
		ID int `json:"id"`
	}
	if err := s.do(http.MethodPost, "/command", nil, payload, &created); err != nil {
		return 0, err
	}
	return created.ID, nil
}

type command struct {
	Status string `json:"status"` // queued|started|completed|failed
	Result string `json:"result"`
}

func (s *Service) getCommand(commandID int) (*command, error) {
	var c command
	if err := s.do(http.MethodGet, fmt.Sprintf("/command/%d", commandID), nil, nil, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

const (
	pollInterval = 10 * time.Second
	pollMax      = 15 * time.Minute
)

// TrackRequest carries the context needed to follow a Lidarr search command
// and persist the pending reconciliation so an import webhook or the 24-hour
// periodic sweep finishes matching it into Plex.
type TrackRequest struct {
	UserID         int64
	NotificationID string
	CommandID      int
	ArtistID       int
	AlbumID        int
	ArtistName     string
	AlbumTitle     string
	TrackTitle     string
	Reconcile      matching.ReconcileTarget
}

// WebhookPayload mirrors Lidarr's WebhookImportPayload (and common event fields).
type WebhookPayload struct {
	EventType string `json:"eventType"`
	Artist    *struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
		Path string `json:"path"`
	} `json:"artist"`
	Album *struct {
		ID    int    `json:"id"`
		Title string `json:"title"`
	} `json:"album"`
	TrackFiles []struct {
		Path string `json:"path"`
	} `json:"trackFiles"`
	Message string `json:"message"`
}

// TrackSearch persists the pending request, polls Lidarr's search command
// until it finishes (or wakes early if an import webhook arrives), then runs
// an initial fast Plex reconcile window before handing off to the webhook +
// 24-hour periodic fallback sweep. Meant to be run in its own goroutine.
func (s *Service) TrackSearch(req TrackRequest) {
	if s.db != nil && req.Reconcile.MissingTrackID != 0 {
		if err := db.UpsertLidarrRequest(s.db, db.LidarrRequest{
			UserID:         req.UserID,
			MissingTrackID: req.Reconcile.MissingTrackID,
			ArtistID:       req.ArtistID,
			AlbumID:        req.AlbumID,
			ArtistName:     req.ArtistName,
			AlbumTitle:     req.AlbumTitle,
			TrackTitle:     req.TrackTitle,
		}); err != nil {
			slog.Warn("[Lidarr] Failed to persist pending request", "error", err, "missingTrackId", req.Reconcile.MissingTrackID)
		}
	}

	wake := s.registerWaiter(req.Reconcile.MissingTrackID)
	defer s.unregisterWaiter(req.Reconcile.MissingTrackID, wake)

	start := time.Now()
	for time.Since(start) < pollMax {
		select {
		case importedFiles := <-wake:
			slog.Info("[Lidarr] Import webhook arrived during search", "component", "lidarr", "missingTrackId", req.Reconcile.MissingTrackID)
			s.reconcileAfterWebhook(req.UserID, req.NotificationID, req.TrackTitle, req.Reconcile, importedFiles)
			return
		case <-time.After(pollInterval):
		}

		cmd, err := s.getCommand(req.CommandID)
		if err != nil {
			slog.Warn("[Lidarr] Failed to poll command", "commandId", req.CommandID, "error", err)
			continue
		}
		if cmd.Status == "completed" {
			slog.Info("[Lidarr] Search command completed", "component", "lidarr", "commandId", req.CommandID, "userId", req.UserID, "durationMs", time.Since(start).Milliseconds())
			detail := "Search complete - waiting for Lidarr to grab and import it"
			s.updateNotif(req.UserID, req.NotificationID, notifications.Patch{Detail: &detail})
			s.reconcileInitialWindow(req.UserID, req.NotificationID, req.Reconcile, wake)
			return
		}
		if cmd.Status == "failed" {
			slog.Warn("[Lidarr] Search command failed", "component", "lidarr", "commandId", req.CommandID, "userId", req.UserID, "durationMs", time.Since(start).Milliseconds(), "result", cmd.Result)
			if s.db != nil && req.Reconcile.MissingTrackID != 0 {
				logging.Check(db.DeleteLidarrRequestByMissingTrack(s.db, req.Reconcile.MissingTrackID))
			}
			status := notifications.StatusError
			detail := cmd.Result
			if detail == "" {
				detail = "Lidarr search failed"
			}
			s.updateNotif(req.UserID, req.NotificationID, notifications.Patch{Status: &status, Detail: &detail})
			return
		}
		detail := fmt.Sprintf("Searching (%s)...", cmd.Status)
		s.updateNotif(req.UserID, req.NotificationID, notifications.Patch{Detail: &detail})
	}
	slog.Error("[Lidarr] Timed out waiting for search command to finish", "commandId", req.CommandID, "userId", req.UserID)
	status, detail := notifications.StatusError, "Timed out waiting for Lidarr"
	s.updateNotif(req.UserID, req.NotificationID, notifications.Patch{Status: &status, Detail: &detail})
}

func (s *Service) registerWaiter(missingTrackID int64) chan []string {
	ch := make(chan []string, 1)
	if missingTrackID == 0 {
		return ch
	}
	s.waitersMu.Lock()
	if s.waiters == nil {
		s.waiters = map[int64]chan []string{}
	}
	s.waiters[missingTrackID] = ch
	s.waitersMu.Unlock()
	return ch
}

func (s *Service) unregisterWaiter(missingTrackID int64, ch chan []string) {
	if missingTrackID == 0 {
		return
	}
	s.waitersMu.Lock()
	if s.waiters[missingTrackID] == ch {
		delete(s.waiters, missingTrackID)
	}
	s.waitersMu.Unlock()
}

func (s *Service) hasWaiter(missingTrackID int64) bool {
	s.waitersMu.Lock()
	_, ok := s.waiters[missingTrackID]
	s.waitersMu.Unlock()
	return ok
}

func (s *Service) claimOrWakeWaiter(missingTrackID int64, importedFiles []string) chan []string {
	if missingTrackID == 0 {
		return nil
	}
	s.waitersMu.Lock()
	defer s.waitersMu.Unlock()
	if s.waiters == nil {
		s.waiters = map[int64]chan []string{}
	}
	if ch, ok := s.waiters[missingTrackID]; ok {
		select {
		case ch <- importedFiles:
		default:
		}
		return nil
	}
	ch := make(chan []string, 1)
	s.waiters[missingTrackID] = ch
	return ch
}

func (s *Service) updateNotif(userID int64, notificationID string, patch notifications.Patch) {
	if s.notifications == nil || notificationID == "" {
		return
	}
	s.notifications.Update(userID, notificationID, patch)
}

func (s *Service) reconcileInitialWindow(userID int64, notificationID string, target matching.ReconcileTarget, wake <-chan []string) {
	maxAttempts := s.initialMaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 10
	}
	wait := s.initialPollWait
	if wait <= 0 {
		wait = 30 * time.Second
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		detail := fmt.Sprintf("Waiting for Lidarr to import and Plex to find it (%d/%d)", attempt, maxAttempts)
		s.updateNotif(userID, notificationID, notifications.Patch{Detail: &detail})

		select {
		case importedFiles := <-wake:
			s.reconcileAfterWebhook(userID, notificationID, "", target, importedFiles)
			return
		case <-time.After(wait):
		}

		outcome := s.tryMatchOnce(userID, target, nil)
		switch outcome {
		case matchInserted:
			status, done, progress := notifications.StatusSuccess, "Downloaded and matched via Lidarr", 100
			s.updateNotif(userID, notificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &done})
			return
		case matchAlreadyGone:
			status, done, progress := notifications.StatusSuccess, "Already matched in Plex", 100
			s.updateNotif(userID, notificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &done})
			return
		}
	}

	// Keep the lidarr_requests row in SQLite: either Lidarr's import webhook
	// or the 5-minute periodic fallback sweep will pick it up for up to 24h.
	status, progress := notifications.StatusSuccess, 100
	detail := "Lidarr search sent — waiting for import (auto-matches for 24h)"
	s.updateNotif(userID, notificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &detail})
}

func (s *Service) reconcileAfterWebhook(userID int64, notificationID, trackTitle string, target matching.ReconcileTarget, importedFiles []string) {
	s.queuePlexScan(target)
	maxAttempts := s.webhookMaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 6
	}
	wait := s.webhookPollWait
	if wait <= 0 {
		wait = 10 * time.Second
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if notificationID != "" {
			detail := fmt.Sprintf("Lidarr imported — checking Plex (%d/%d)", attempt, maxAttempts)
			s.updateNotif(userID, notificationID, notifications.Patch{Detail: &detail})
		}
		time.Sleep(wait)
		outcome := s.tryMatchOnce(userID, target, importedFiles)
		switch outcome {
		case matchInserted:
			if notificationID != "" {
				status, done, progress := notifications.StatusSuccess, "Downloaded and matched via Lidarr", 100
				s.updateNotif(userID, notificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &done})
			} else if s.notifications != nil {
				title := trackTitle
				if title == "" {
					title = "Lidarr import"
				}
				s.notifications.Add(userID, notifications.TypeLidarr, title, "Downloaded and matched via Lidarr", notifications.StatusSuccess, nil)
			}
			return
		case matchAlreadyGone:
			if notificationID != "" {
				status, done, progress := notifications.StatusSuccess, "Already matched in Plex", 100
				s.updateNotif(userID, notificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &done})
			}
			return
		}
	}
	if notificationID != "" {
		status, progress := notifications.StatusSuccess, 100
		detail := "Lidarr imported — Plex has not indexed it yet (will keep checking for 24h)"
		s.updateNotif(userID, notificationID, notifications.Patch{Status: &status, Progress: &progress, Detail: &detail})
	}
}

type matchOutcome int

const (
	matchNotYet matchOutcome = iota
	matchInserted
	matchAlreadyGone
)

// tryMatchOnce checks Plex once for target.MissingTrackID and inserts it into
// its playlist on match. importedFiles (optional relative path suffixes from a
// Lidarr import webhook) provide a file-path fallback if tags don't match.
func (s *Service) tryMatchOnce(userID int64, target matching.ReconcileTarget, importedFiles []string) matchOutcome {
	return s.tryMatchWithClient(userID, target, importedFiles, nil, nil)
}

func (s *Service) tryMatchWithClient(userID int64, target matching.ReconcileTarget, importedFiles []string, client *plex.Client, settings *matching.Settings) matchOutcome {
	if s.db == nil || target.ServerURL == "" || target.LibraryID == "" {
		return matchNotYet
	}
	track, err := db.GetMissingTrackByID(s.db, userID, target.MissingTrackID)
	if err != nil {
		logging.Check(err)
		return matchNotYet
	}
	if track == nil {
		logging.Check(db.DeleteLidarrRequestByMissingTrack(s.db, target.MissingTrackID))
		return matchAlreadyGone
	}

	if client == nil {
		client = plex.NewClient(target.ServerURL, target.PlexToken, "", "Playlist Lab")
	}
	var matchSettings matching.Settings
	if settings != nil {
		matchSettings = *settings
	} else {
		settingsJSON := logging.Value(db.GetMatchingSettingsJSON(s.db, userID))
		matchSettings = matching.SettingsFromJSON(settingsJSON)
	}
	matched, err := matching.MatchPlaylist(
		[]matching.Track{{Title: track.Title, Artist: track.Artist, Album: track.Album.String}},
		client, target.LibraryID, matchSettings, nil, nil, nil,
	)
	if err != nil {
		slog.Warn("[Lidarr] Reconciliation attempt failed", "error", err, "missingTrackId", target.MissingTrackID)
		return matchNotYet
	}

	ratingKey := ""
	if len(matched) > 0 && matched[0].Matched {
		ratingKey = matched[0].PlexRatingKey
	} else if len(importedFiles) > 0 {
		if found, matchedPath, ferr := client.FindTrackByFiles(target.LibraryID, track.Title, importedFiles); ferr != nil {
			slog.Warn("[Lidarr] Lookup by imported file failed", "error", ferr, "missingTrackId", target.MissingTrackID)
		} else if found != nil {
			ratingKey = found.RatingKey
			slog.Info("[Lidarr] Matched import by file path", "missingTrackId", target.MissingTrackID, "ratingKey", ratingKey, "file", matchedPath)
			if err := db.RecordManualMatches(s.db, userID, []db.ManualMatchInput{{
				Title: track.Title, Artist: track.Artist, Album: track.Album.String, PlexRatingKey: ratingKey,
			}}); err != nil {
				slog.Warn("[Lidarr] Failed to remember file-path match", "error", err, "missingTrackId", target.MissingTrackID)
			}
		}
	}
	if ratingKey == "" {
		return matchNotYet
	}

	pt := matching.PlaylistTarget{ServerClientID: target.ServerClientID, LibraryID: target.LibraryID}
	if matching.InsertMatchedTrackIntoPlaylist(s.db, client, pt, *track, ratingKey) {
		logging.Check(db.DeleteLidarrRequestByMissingTrack(s.db, target.MissingTrackID))
		return matchInserted
	}
	return matchNotYet
}

func (s *Service) queuePlexScan(target matching.ReconcileTarget) {
	if target.ServerURL == "" || target.LibraryID == "" {
		return
	}
	key := [2]string{target.ServerURL, target.LibraryID}
	s.scanMu.Lock()
	if s.pendingScans == nil {
		s.pendingScans = map[[2]string]bool{}
	}
	if s.pendingScans[key] {
		s.scanMu.Unlock()
		return
	}
	s.pendingScans[key] = true
	s.scanMu.Unlock()

	delay := s.scanDebounce
	if delay <= 0 {
		delay = 3 * time.Second
	}
	s.pendingWG.Add(1)
	time.AfterFunc(delay, func() {
		defer s.pendingWG.Done()
		s.scanMu.Lock()
		delete(s.pendingScans, key)
		s.scanMu.Unlock()
		client := plex.NewClient(target.ServerURL, target.PlexToken, "", "Playlist Lab")
		if err := client.ScanLibrary(target.LibraryID, ""); err != nil {
			slog.Warn("[Lidarr] Could not trigger a Plex library scan", "error", err)
		}
	})
}

func (s *Service) resolveReconcileTarget(req db.LidarrRequest) (matching.ReconcileTarget, bool) {
	if s.db == nil {
		return matching.ReconcileTarget{}, false
	}
	user, err := db.GetUserByID(s.db, req.UserID)
	if err != nil || user == nil {
		logging.Check(err)
		return matching.ReconcileTarget{}, false
	}
	srv, err := db.GetUserMusicServer(s.db, req.UserID)
	if err != nil || srv == nil || !srv.LibraryID.Valid || srv.LibraryID.String == "" {
		logging.Check(err)
		return matching.ReconcileTarget{}, false
	}
	return matching.ReconcileTarget{
		MissingTrackID: req.MissingTrackID,
		ServerURL:      srv.ServerURL,
		PlexToken:      plex.ResolveToken(user.PlexToken, srv.AccessToken.String),
		LibraryID:      srv.LibraryID.String,
		ServerClientID: srv.ServerClientID,
	}, true
}

// importedFileSuffixes turns Lidarr's absolute TrackFile paths into relative
// suffixes suitable for plex.Client.FindTrackByFile (which checks "/"+relPath).
func importedFileSuffixes(payload WebhookPayload) []string {
	var artistParent string
	if payload.Artist != nil && payload.Artist.Path != "" {
		artistParent = filepath.Dir(filepath.Clean(strings.ReplaceAll(payload.Artist.Path, "\\", "/")))
	}
	var out []string
	for _, tf := range payload.TrackFiles {
		p := strings.TrimSpace(strings.ReplaceAll(tf.Path, "\\", "/"))
		if p == "" {
			continue
		}
		if artistParent != "" && artistParent != "/" && artistParent != "." {
			prefix := strings.TrimSuffix(artistParent, "/") + "/"
			if strings.HasPrefix(p, prefix) {
				out = append(out, strings.TrimPrefix(p, prefix))
				continue
			}
		}
		parts := strings.Split(strings.Trim(p, "/"), "/")
		if len(parts) >= 3 {
			out = append(out, strings.Join(parts[len(parts)-3:], "/"))
		} else if len(parts) > 0 {
			out = append(out, strings.Join(parts, "/"))
		}
	}
	return out
}

// HandleImportWebhook processes a Lidarr webhook payload, immediately waking
// any matching pending reconciliations or launching an async Plex scan+match.
// Returns the number of pending requests matched.
func (s *Service) HandleImportWebhook(payload WebhookPayload) int {
	event := strings.ToLower(strings.TrimSpace(payload.EventType))
	if s.db == nil {
		return 0
	}
	var artistID, albumID int
	var artistName string
	if payload.Artist != nil {
		artistID = payload.Artist.ID
		artistName = payload.Artist.Name
	}
	if payload.Album != nil {
		albumID = payload.Album.ID
	}

	switch event {
	case "download":
		reqs, err := db.FindMatchingLidarrRequests(s.db, artistID, albumID, artistName)
		if err != nil {
			slog.Warn("[Lidarr] Webhook lookup failed", "error", err)
			return 0
		}
		files := importedFileSuffixes(payload)
		for _, req := range reqs {
			ch := s.claimOrWakeWaiter(req.MissingTrackID, files)
			if ch == nil {
				continue
			}
			reqCopy := req
			s.pendingWG.Add(1)
			go func() {
				defer s.pendingWG.Done()
				defer s.unregisterWaiter(reqCopy.MissingTrackID, ch)
				defer func() {
					if r := recover(); r != nil {
						slog.Error("[Lidarr] Webhook reconcile panicked", "panic", r, "stack", string(debug.Stack()))
					}
				}()
				target, ok := s.resolveReconcileTarget(reqCopy)
				if !ok {
					return
				}
				s.reconcileAfterWebhook(reqCopy.UserID, "", reqCopy.TrackTitle, target, files)
			}()
		}
		slog.Info("[Lidarr] Processed import webhook", "component", "lidarr", "artistId", artistID, "albumId", albumID, "matchedRequests", len(reqs))
		return len(reqs)

	case "downloadfailure", "importfailure":
		reqs, err := db.FindMatchingLidarrRequests(s.db, artistID, albumID, artistName)
		if err != nil {
			slog.Warn("[Lidarr] Failure webhook lookup failed", "error", err)
			return 0
		}
		detail := strings.TrimSpace(payload.Message)
		if detail == "" {
			detail = "Lidarr reported a download/import failure"
		}
		for _, req := range reqs {
			if s.notifications != nil {
				title := req.TrackTitle
				if title == "" {
					title = "Lidarr download"
				}
				s.notifications.Add(req.UserID, notifications.TypeLidarr, title, detail, notifications.StatusError, nil)
			}
		}
		return len(reqs)
	}
	return 0
}

// CheckPending runs the periodic fallback sweep (up to 24h) for pending Lidarr
// requests in case a webhook wasn't configured or fired before Plex indexed.
func (s *Service) CheckPending() {
	if s.db == nil {
		return
	}
	maxAge := s.pendingMaxAge
	if maxAge <= 0 {
		maxAge = 24 * time.Hour
	}
	expired, err := db.PopExpiredLidarrRequests(s.db, maxAge)
	if err != nil {
		slog.Warn("[Lidarr] Failed to expire old requests", "error", err)
	}
	for _, req := range expired {
		if s.notifications != nil {
			title := req.TrackTitle
			if title == "" {
				title = "Lidarr download"
			}
			s.notifications.Add(req.UserID, notifications.TypeLidarr, title, "Lidarr download did not appear in Plex within 24h — use Retry", notifications.StatusError, nil)
		}
	}

	active, err := db.GetActiveLidarrRequests(s.db, maxAge)
	if err != nil {
		slog.Warn("[Lidarr] Failed to load pending requests", "error", err)
		return
	}
	type userSweepCtx struct {
		target   matching.ReconcileTarget
		client   *plex.Client
		settings matching.Settings
		ok       bool
	}
	userCache := map[int64]userSweepCtx{}
	for _, req := range active {
		if s.hasWaiter(req.MissingTrackID) {
			continue
		}
		uc, cached := userCache[req.UserID]
		if !cached {
			t, ok := s.resolveReconcileTarget(req)
			if ok {
				settingsJSON := logging.Value(db.GetMatchingSettingsJSON(s.db, req.UserID))
				uc = userSweepCtx{
					target:   t,
					client:   plex.NewClient(t.ServerURL, t.PlexToken, "", "Playlist Lab"),
					settings: matching.SettingsFromJSON(settingsJSON),
					ok:       true,
				}
			}
			userCache[req.UserID] = uc
		}
		if !uc.ok {
			continue
		}
		target := uc.target
		target.MissingTrackID = req.MissingTrackID
		if s.tryMatchWithClient(req.UserID, target, nil, uc.client, &uc.settings) == matchInserted && s.notifications != nil {
			title := req.TrackTitle
			if title == "" {
				title = "Lidarr import"
			}
			s.notifications.Add(req.UserID, notifications.TypeLidarr, title, "Downloaded and matched via Lidarr", notifications.StatusSuccess, nil)
		}
	}
}

// WaitPending waits for any in-flight webhook reconcile workers to finish.
func (s *Service) WaitPending(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.pendingWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
