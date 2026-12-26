// Package deemix searches, downloads, decrypts, and tags missing tracks
// directly from Deezer - a Go port of deemix-server's own core (the
// deemix/deezer-js npm packages), rather than talking to a separate Node
// process over HTTP. See dzclient.go for the Deezer API client,
// decrypt.go for the Blowfish stream cipher, tag.go for ID3/FLAC tagging,
// and download.go for the queue/download orchestration; this file holds
// the public Service API (search, queue, poll, reconcile into a
// Plex playlist) that the rest of the app already depends on.
package deemix

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/pulse"
	"github.com/drevilish/playlist-lab/internal/services/limiter"
	"github.com/drevilish/playlist-lab/internal/services/matching"
	"github.com/drevilish/playlist-lab/internal/services/musicbrainz"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

// Config is the subset of config.Config this package needs - passed in
// directly rather than importing the config package, so this stays testable
// without a real environment.
type Config struct {
	ARL string // Deezer account ARL cookie this app logs in with
}

type SearchResult struct {
	ID       int    `json:"id"`
	Title    string `json:"title"`
	Link     string `json:"link"`
	Duration int    `json:"duration"`
	Artist   struct {
		Name string `json:"name"`
	} `json:"artist"`
	Album struct {
		Title      string `json:"title"`
		ID         int    `json:"id"`
		CoverSmall string `json:"cover_small"`
	} `json:"album"`
}

type AlbumSearchResult struct {
	ID         int    `json:"id"`
	Title      string `json:"title"`
	Link       string `json:"link"`
	CoverSmall string `json:"cover_small"`
	NbTracks   int    `json:"nb_tracks"`
	RecordType string `json:"record_type"`
	Artist     struct {
		Name string `json:"name"`
	} `json:"artist"`
}

type PlaylistSearchResult struct {
	ID           int    `json:"id"`
	Title        string `json:"title"`
	Link         string `json:"link"`
	PictureSmall string `json:"picture_small"`
	NbTracks     int    `json:"nb_tracks"`
	User         struct {
		Name string `json:"name"`
	} `json:"user"`
}

type ArtistSearchResult struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	Link         string `json:"link"`
	PictureSmall string `json:"picture_small"`
	NbAlbum      int    `json:"nb_album"`
	NbFan        int    `json:"nb_fan"`
}

// QueueEntry is a snapshot of one item in the in-memory download queue.
type QueueEntry struct {
	UUID   string
	Item   QueueItem
	Active bool
	Error  string
}

type queueError struct {
	Message string `json:"message"`
}

// QueueItem is one in-progress or finished download's state, keyed by uuid
// in Service.queue. Status is one of inQueue|downloading|completed|withErrors|failed.
type QueueItem struct {
	UserID     int64          `json:"-"`
	Watchers   map[int64]bool `json:"-"`
	Source     string         `json:"source,omitempty"`
	Type       string       `json:"type,omitempty"`
	ItemID     string       `json:"id,omitempty"`
	Bitrate    string       `json:"bitrate,omitempty"`
	Explicit   bool         `json:"explicit,omitempty"`
	Status     string       `json:"status"`
	Progress   int          `json:"progress"`
	Title      string       `json:"title"`
	Artist     string       `json:"artist"`
	Size       int          `json:"size"`
	Downloaded int          `json:"downloaded"`
	Failed     int          `json:"failed,omitempty"`
	Errors     []queueError `json:"errors"`
	// Path is a finished single-track download's file, so reconcile can
	// find it in Plex by location when the tags don't pass the match gate.
	Path string `json:"-"`
	// OutputPath is the directory containing an album download's files,
	// reported to Lidarr's download client for completed download import.
	OutputPath string `json:"outputPath,omitempty"`
}

// LidarrAlbumResult is one album entry returned by the Lidarr indexer search
// and recent-releases endpoints.
type LidarrAlbumResult struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Link        string `json:"link"`
	ReleaseDate string `json:"releaseDate,omitempty"`
	TrackCount  int    `json:"trackCount"`
	Duration    int    `json:"duration"`
	Explicit    bool   `json:"explicit"`
	RecordType  string `json:"recordType,omitempty"`
}

// AccountStatus describes Deemix readiness, Deezer stream capabilities, and
// download folder settings for the Lidarr plugin.
type AccountStatus struct {
	OK                 bool   `json:"ok"`
	ARLConfigured      bool   `json:"arlConfigured"`
	CanStreamHQ        bool   `json:"canStreamHQ"`
	CanStreamLossless  bool   `json:"canStreamLossless"`
	DownloadLocation   string `json:"downloadLocation"`
	CreateAlbumFolder  bool   `json:"createAlbumFolder"`
	CreateSingleFolder bool   `json:"createSingleFolder"`
	MaxBitrate         string `json:"maxBitrate"`
	Error              string `json:"error,omitempty"`
}

type QueuedTrack struct {
	UUID   string
	Title  string
	Artist string
	// AlreadyQueued is true when this wasn't a fresh queue add - deemix-server
	// already had this exact track+bitrate queued.
	AlreadyQueued bool
}

// DownloadRequest starts tracking one queued download.
type DownloadRequest struct {
	UserID        int64
	Title         string
	Detail        string
	UUID          string
	AlreadyQueued bool
	// Reconcile names the Plex library to scan when the download finishes,
	// and the missing_tracks row to resolve back to. MissingTrackID 0 (admin
	// downloads, which aren't tied to one row) only triggers the scan.
	Reconcile *matching.ReconcileTarget
}

const (
	pollInterval           = 3 * time.Second // safety net: QueueChanged normally wakes the tracker first
	trackMinGap            = 500 * time.Millisecond
	pollMax                = 30 * time.Minute
	reconcileMaxConcurrent = 3 // ponytail: fixed global cap, make it per-server if one user's big batch starts starving another's.
	resumeMaxAge           = 24 * time.Hour
	scanDebounce           = 3 * time.Second
)

// Service holds the shared Deezer client/queue state and the DB +
// notification store every download needs to report and resume progress.
// One instance is shared app-wide (see cmd/server/main.go).
type Service struct {
	db            *sql.DB
	notifications *notifications.Store
	dz            *dzClient

	settingsMu sync.RWMutex
	settings   Settings

	queueMu         sync.Mutex
	queue           map[string]QueueItem
	activeDownloads map[string]string
	cancels         map[string]context.CancelFunc
	removed         map[string]bool
	downloadsIdle   chan struct{}

	// QueueChanged fires on every change to queue.
	QueueChanged pulse.Signal

	reconcileSlots limiter.Semaphore

	downloadSemMu  sync.Mutex
	downloadSemCap int
	downloadSem    chan struct{}

	scanMu       sync.Mutex
	pendingScans map[[2]string]bool

	lastArlMu    sync.Mutex
	lastArlCheck *ArlCheckResult

	mbMu sync.RWMutex
	mb   *musicbrainz.Client
}

// SetMusicBrainz attaches an optional MusicBrainz client used by
// FindBestMatches to verify whether Deezer candidates are live recordings
// via ISRC before downloading.
func (s *Service) SetMusicBrainz(mb *musicbrainz.Client) {
	s.mbMu.Lock()
	s.mb = mb
	s.mbMu.Unlock()
}

func (s *Service) musicBrainz() *musicbrainz.Client {
	s.mbMu.RLock()
	defer s.mbMu.RUnlock()
	return s.mb
}

type ArlCheckResult struct {
	OK    bool
	Error string
	At    time.Time
}

func New(cfg Config, sqlDB *sql.DB, notifStore *notifications.Store) *Service {
	settings := DefaultSettings()
	if sqlDB != nil {
		settings = LoadSettings(sqlDB)
	}
	return &Service{
		db: sqlDB, notifications: notifStore,
		dz:              newDZClient(cfg.ARL),
		settings:        settings,
		queue:           map[string]QueueItem{},
		activeDownloads: map[string]string{},
		cancels:         map[string]context.CancelFunc{},
		removed:         map[string]bool{},
		reconcileSlots:  limiter.New(reconcileMaxConcurrent),
		pendingScans:    map[[2]string]bool{},
	}
}

// SetARL updates the Deezer ARL this app logs in with (admin settings page)
// and drops the cached session so the next download uses it.
func (s *Service) SetARL(arl string, result *ArlCheckResult) {
	s.dz.setARL(arl)
	s.lastArlMu.Lock()
	s.lastArlCheck = result
	s.lastArlMu.Unlock()
}

// ValidateARL checks a proposed credential with a separate session.
func (s *Service) ValidateARL(arl string) ArlCheckResult {
	candidate := newDZClient(arl)
	candidate.gwLightURL = s.dz.gwLightURL
	return checkARL(candidate)
}

// ARL returns the currently configured Deezer ARL, for prefilling the admin
// settings form.
func (s *Service) ARL() string {
	return s.dz.currentARL()
}

// Settings returns a copy of the currently active download settings - used
// both to prefill the admin settings form and internally wherever a
// download needs a consistent snapshot to work from.
func (s *Service) Settings() Settings {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.settings
}

// ReloadSettings re-reads the admin-saved Deezer download settings (naming
// templates, tag toggles, bitrate, ...) from the DB - called after the admin
// settings form saves so a running process picks up the change without a
// restart, mirroring how SetARL applies immediately.
func (s *Service) ReloadSettings() {
	if s.db == nil {
		return
	}
	settings := LoadSettings(s.db)
	s.settingsMu.Lock()
	s.settings = settings
	s.settingsMu.Unlock()
}

// acquireDownloadSlot bounds total concurrent track downloads across all
// single-track and album jobs to Settings.QueueConcurrency, preventing OOM
// and Deezer throttling during bulk "Deemix All" batches.
func (s *Service) acquireDownloadSlot(ctx context.Context, limit int) (func(), error) {
	if limit < 1 {
		limit = 1
	}
	s.downloadSemMu.Lock()
	if s.downloadSem == nil || s.downloadSemCap != limit {
		s.downloadSem = make(chan struct{}, limit)
		s.downloadSemCap = limit
	}
	sem := s.downloadSem
	s.downloadSemMu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SearchTrack searches Deezer's public track-search API for "term" - the
// raw top results, caller picks one. No login required (deezer-js's api.js
// search_track is unauthenticated).
func (s *Service) SearchTrack(term string) ([]SearchResult, error) {
	if s.Settings().LogSearched {
		slog.Debug("[Deemix] searching", "component", "deemix", "term", term)
	}
	q := url.Values{}
	q.Set("q", term)
	q.Set("index", "0")
	q.Set("limit", "10")

	var data struct {
		Data []SearchResult `json:"data"`
	}
	if err := publicAPIGet("https://api.deezer.com/search/track?"+q.Encode(), &data); err != nil {
		return nil, err
	}
	return data.Data, nil
}

// SearchAlbum searches Deezer's public album-search API for "term".
func (s *Service) SearchAlbum(term string) ([]AlbumSearchResult, error) {
	if s.Settings().LogSearched {
		slog.Debug("[Deemix] searching albums", "component", "deemix", "term", term)
	}
	q := url.Values{}
	q.Set("q", term)
	q.Set("index", "0")
	q.Set("limit", "12")

	var data struct {
		Data []AlbumSearchResult `json:"data"`
	}
	if err := publicAPIGet("https://api.deezer.com/search/album?"+q.Encode(), &data); err != nil {
		return nil, err
	}
	return data.Data, nil
}

// SearchPlaylist searches Deezer's public playlist-search API for "term".
func (s *Service) SearchPlaylist(term string) ([]PlaylistSearchResult, error) {
	q := url.Values{}
	q.Set("q", term)
	q.Set("index", "0")
	q.Set("limit", "6")

	var data struct {
		Data []PlaylistSearchResult `json:"data"`
	}
	if err := publicAPIGet("https://api.deezer.com/search/playlist?"+q.Encode(), &data); err != nil {
		return nil, err
	}
	return data.Data, nil
}

// SearchArtist searches Deezer's public artist-search API for "term".
func (s *Service) SearchArtist(term string) ([]ArtistSearchResult, error) {
	q := url.Values{}
	q.Set("q", term)
	q.Set("index", "0")
	q.Set("limit", "5")

	var data struct {
		Data []ArtistSearchResult `json:"data"`
	}
	if err := publicAPIGet("https://api.deezer.com/search/artist?"+q.Encode(), &data); err != nil {
		return nil, err
	}
	return data.Data, nil
}

// ArtistAlbums returns an artist's releases (albums, EPs, singles) from Deezer.
func (s *Service) ArtistAlbums(artistID int) ([]AlbumSearchResult, error) {
	var data struct {
		Data []AlbumSearchResult `json:"data"`
	}
	endpoint := fmt.Sprintf("https://api.deezer.com/artist/%d/albums?limit=25", artistID)
	if err := publicAPIGet(endpoint, &data); err != nil {
		return nil, err
	}
	return data.Data, nil
}

// ArtistTopTracks returns an artist's top tracks from Deezer.
func (s *Service) ArtistTopTracks(artistID int) ([]SearchResult, error) {
	var data struct {
		Data []SearchResult `json:"data"`
	}
	endpoint := fmt.Sprintf("https://api.deezer.com/artist/%d/top?limit=15", artistID)
	if err := publicAPIGet(endpoint, &data); err != nil {
		return nil, err
	}
	return data.Data, nil
}

// ListQueue returns a snapshot of the in-memory download queue with active
// downloads listed before completed/failed/cancelled ones. Non-admin callers
// only see their own downloads.
func (s *Service) ListQueue(userID int64, isAdmin bool) []QueueEntry {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	active := make([]QueueEntry, 0, len(s.queue))
	finished := make([]QueueEntry, 0, len(s.queue))
	for uuid, item := range s.queue {
		if !isAdmin && item.UserID != userID && !item.Watchers[userID] {
			continue
		}
		entry := QueueEntry{UUID: uuid, Item: item, Active: item.active()}
		if len(item.Errors) > 0 {
			entry.Error = item.Errors[0].Message
		}
		if entry.Active {
			active = append(active, entry)
		} else {
			finished = append(finished, entry)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].UUID < active[j].UUID })
	sort.Slice(finished, func(i, j int) bool { return finished[i].UUID < finished[j].UUID })
	return append(active, finished...)
}

func (s *Service) registerCancel(uuid string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	s.queueMu.Lock()
	if s.cancels == nil {
		s.cancels = map[string]context.CancelFunc{}
	}
	if s.removed[uuid] {
		s.queueMu.Unlock()
		cancel()
		return ctx, func() {
			s.queueMu.Lock()
			delete(s.removed, uuid)
			s.queueMu.Unlock()
		}
	}
	if cur, ok := s.queue[uuid]; ok && cur.Status == "cancelled" {
		s.queueMu.Unlock()
		cancel()
		return ctx, func() {}
	}
	s.cancels[uuid] = cancel
	s.queueMu.Unlock()
	return ctx, func() {
		s.queueMu.Lock()
		delete(s.cancels, uuid)
		delete(s.removed, uuid)
		s.queueMu.Unlock()
		cancel()
	}
}

// CancelDownload aborts an in-progress or queued download by UUID if the
// caller owns it or is an admin.
func (s *Service) CancelDownload(uuid string, userID int64, isAdmin bool) bool {
	s.queueMu.Lock()
	item, ok := s.queue[uuid]
	if !ok || !item.active() || (!isAdmin && item.UserID != userID) {
		s.queueMu.Unlock()
		return false
	}
	item.Status = "cancelled"
	item.Errors = nil
	s.queue[uuid] = item
	cancel := s.cancels[uuid]
	delete(s.cancels, uuid)
	key, _, _ := strings.Cut(uuid, "/")
	if s.activeDownloads[key] == uuid {
		delete(s.activeDownloads, key)
		if len(s.activeDownloads) == 0 && s.downloadsIdle != nil {
			close(s.downloadsIdle)
			s.downloadsIdle = nil
		}
	}
	time.AfterFunc(pollMax, func() {
		s.queueMu.Lock()
		delete(s.queue, uuid)
		s.queueMu.Unlock()
		s.QueueChanged.Notify()
	})
	s.queueMu.Unlock()
	s.QueueChanged.Notify()
	if cancel != nil {
		cancel()
	}
	slog.Info("[Deemix] Download cancelled", "component", "deemix", "uuid", uuid, "title", item.Title)
	return true
}

// ClearCompletedQueue removes all finished (completed, failed, withErrors,
// cancelled) items belonging to userID (or all items for admins) and returns
// how many were cleared.
func (s *Service) ClearCompletedQueue(userID int64, isAdmin bool) int {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	cleared := 0
	for uuid, item := range s.queue {
		if !item.active() && item.Source != "lidarr" && (isAdmin || item.UserID == userID) {
			delete(s.queue, uuid)
			delete(s.cancels, uuid)
			cleared++
		}
	}
	if cleared > 0 {
		s.QueueChanged.Notify()
	}
	return cleared
}

// ScoredMatch is one FindBestMatches result: the raw hit plus the score it
// got against the searched-for track.
type ScoredMatch struct {
	Match SearchResult
	Score float64
}

// FindBestMatches picks the best of a search's top hits, scored the same
// way a Plex candidate is (via matching.ScorePlexCandidate on the fields
// title/artist/album), or returns nothing when none of them clears the
// user's minMatchScore gate. A missing track is often missing because it
// isn't in Deezer's catalogue either, and downloading the closest unrelated
// hit would pollute the library permanently - taking the raw top hit
// unconditionally is exactly wrong here.
func (s *Service) FindBestMatches(title, artist string, settings matching.Settings, limit int) ([]ScoredMatch, error) {
	results, err := s.SearchTrack(strings.TrimSpace(artist + " " + title))
	if err != nil {
		return nil, err
	}
	minScore := settings.MinMatchScore
	if minScore <= 1 {
		minScore *= 100
	}

	var scored []ScoredMatch
	for _, m := range results {
		sourceArtist := artist
		if sourceArtist == "" {
			sourceArtist = m.Artist.Name
		}
		source := matching.Track{Title: title, Artist: sourceArtist, Album: m.Album.Title}
		candidate := plex.Track{Title: m.Title, GrandparentTitle: m.Artist.Name, ParentTitle: m.Album.Title}

		variants := matching.BuildAllVariants(source)
		effective, gate := matching.PickEffectiveVariant(variants, candidate, settings)
		if !gate.Passes {
			continue
		}
		score := matching.ScorePlexCandidate(effective.Title, effective.Artist, candidate, settings).Score
		if score >= minScore {
			scored = append(scored, ScoredMatch{Match: m, Score: score})
		}
	}

	// Highest score first so MusicBrainz checks stop as soon as we have `limit`
	// confirmed non-live winners.
	for i := 1; i < len(scored); i++ {
		for j := i; j > 0 && scored[j].Score > scored[j-1].Score; j-- {
			scored[j], scored[j-1] = scored[j-1], scored[j]
		}
	}

	mb := s.musicBrainz()
	wantLive := matching.HasAlternateVersionIndicator(title)
	if mb != nil && !wantLive && len(scored) > 0 {
		filtered := make([]ScoredMatch, 0, len(scored))
		confirmed := 0
		for i, sm := range scored {
			if sm.Match.ID > 0 {
				if isrc := s.fetchTrackISRC(sm.Match.ID); isrc != "" {
					if isLive, found := mb.IsLiveByISRC(context.Background(), isrc); found && isLive {
						slog.Info("[Deemix] penalizing live Deezer candidate via MusicBrainz", "component", "deemix", "trackId", sm.Match.ID, "isrc", isrc, "title", sm.Match.Title)
						sm.Score = max(0, sm.Score-35)
					} else {
						confirmed++
					}
				} else {
					confirmed++
				}
			}
			if sm.Score >= minScore {
				filtered = append(filtered, sm)
			}
			// scored is sorted descending and MusicBrainz only penalizes, so once
			// we have `limit` confirmed winners whose lowest score >= the next
			// unchecked candidate, remaining candidates cannot overtake them.
			if limit > 0 && confirmed >= limit && len(filtered) >= limit {
				if i+1 >= len(scored) || filtered[limit-1].Score >= scored[i+1].Score {
					break
				}
			}
		}
		scored = filtered
		for i := 1; i < len(scored); i++ {
			for j := i; j > 0 && scored[j].Score > scored[j-1].Score; j-- {
				scored[j], scored[j-1] = scored[j-1], scored[j]
			}
		}
	}
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	return scored, nil
}

func (s *Service) fetchTrackISRC(trackID int) string {
	var data struct {
		ISRC string `json:"isrc"`
	}
	if err := publicAPIGet(fmt.Sprintf("https://api.deezer.com/track/%d", trackID), &data); err != nil {
		logging.Check(err)
		return ""
	}
	return strings.TrimSpace(data.ISRC)
}

// getAlbumTrackCount reads Deezer's own public catalogue API (no auth, same
// one deemix reads metadata from) to check whether a match's release is a
// real multi-track album/EP. Returns (0, false) on any failure so the
// caller falls back to downloading just the matched track.
func (s *Service) getAlbumTrackCount(albumID int) (int, bool) {
	var data struct {
		NbTracks int `json:"nb_tracks"`
	}
	if err := publicAPIGet(fmt.Sprintf("https://api.deezer.com/album/%d", albumID), &data); err != nil {
		slog.Warn("[Deemix] Failed to fetch album track count, downloading matched track only", "albumId", albumID, "error", err)
		return 0, false
	}
	return data.NbTracks, true
}

// ResolveDownloadURL picks what to queue for a search match: the track
// itself, unless it's one of several tracks on a real album/EP, in which
// case the whole album is queued so the rest downloads along with it.
func (s *Service) ResolveDownloadURL(match SearchResult) string {
	count, ok := 0, false
	if match.Album.ID != 0 {
		count, ok = s.getAlbumTrackCount(match.Album.ID)
	}
	return resolveDownloadURL(match, count, ok)
}

// resolveDownloadURL is ResolveDownloadURL's decision logic, split out so it
// can be tested without a real call to Deezer's public API.
func resolveDownloadURL(match SearchResult, trackCount int, trackCountKnown bool) string {
	if match.Album.ID == 0 {
		return match.Link
	}
	if trackCountKnown && trackCount > 1 {
		return fmt.Sprintf("https://www.deezer.com/album/%d", match.Album.ID)
	}
	return match.Link
}

func parseTrackOrAlbumURL(u string) (typ, id string, ok bool) {
	for _, t := range []string{"track", "album"} {
		marker := "/" + t + "/"
		if idx := strings.Index(u, marker); idx != -1 {
			rest := u[idx+len(marker):]
			end := strings.IndexAny(rest, "/?")
			if end == -1 {
				end = len(rest)
			}
			id = rest[:end]
			if id != "" {
				if _, err := strconv.Atoi(id); err == nil {
					return t, id, true
				}
			}
		}
	}
	return "", "", false
}

// setQueueItem writes uuid's current state into the in-memory queue - the
// only writer besides QueueDownload's initial insert is download.go's
// per-track progress reporting.
func (s *Service) setQueueItem(uuid string, item QueueItem) {
	s.queueMu.Lock()
	if s.removed[uuid] {
		s.queueMu.Unlock()
		return
	}
	previous := s.queue[uuid]
	if previous.Status == "cancelled" {
		s.queueMu.Unlock()
		return
	}
	if item.UserID == 0 {
		item.UserID = previous.UserID
	}
	if len(item.Watchers) == 0 && len(previous.Watchers) > 0 {
		item.Watchers = previous.Watchers
	}
	if item.Source == "" {
		item.Source = previous.Source
	}
	if item.Type == "" {
		item.Type = previous.Type
	}
	if item.ItemID == "" {
		item.ItemID = previous.ItemID
	}
	if item.Bitrate == "" {
		item.Bitrate = previous.Bitrate
	}
	if !item.Explicit {
		item.Explicit = previous.Explicit
	}
	if item.OutputPath == "" {
		item.OutputPath = previous.OutputPath
	}
	s.queue[uuid] = item
	if previous.active() && !item.active() {
		delete(s.cancels, uuid)
		key, _, _ := strings.Cut(uuid, "/")
		if s.activeDownloads[key] == uuid {
			delete(s.activeDownloads, key)
			if len(s.activeDownloads) == 0 && s.downloadsIdle != nil {
				close(s.downloadsIdle)
				s.downloadsIdle = nil
			}
		}
		retain := pollMax
		if item.Source == "lidarr" {
			retain = resumeMaxAge
		}
		time.AfterFunc(retain, func() {
			s.queueMu.Lock()
			if cur, ok := s.queue[uuid]; ok && !cur.active() {
				delete(s.queue, uuid)
			}
			s.queueMu.Unlock()
			s.QueueChanged.Notify()
		})
	}
	s.queueMu.Unlock()
	s.QueueChanged.Notify()
}

func (item QueueItem) active() bool {
	return item.Status == "inQueue" || item.Status == "downloading"
}

// queueTrack looks up active work and, if provided, atomically reserves a replacement.
func (s *Service) queueTrack(key string, candidate *QueueItem) QueuedTrack {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if id, ok := s.activeDownloads[key]; ok {
		item := s.queue[id]
		return QueuedTrack{UUID: id, Title: item.Title, Artist: item.Artist, AlreadyQueued: true}
	}
	if candidate == nil {
		return QueuedTrack{}
	}
	id := key + "/" + rand.Text()
	if s.downloadsIdle == nil {
		s.downloadsIdle = make(chan struct{})
	}
	s.activeDownloads[key] = id
	s.queue[id] = *candidate
	s.QueueChanged.Notify()
	return QueuedTrack{UUID: id, Title: candidate.Title, Artist: candidate.Artist}
}

// WaitDownloads gives active download workers time to publish their files.
func (s *Service) WaitDownloads(ctx context.Context) error {
	s.queueMu.Lock()
	idle := s.downloadsIdle
	s.queueMu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// GetQueueItem reads one item's live status/progress out of the in-memory
// queue - nil, nil if it was never queued or has already been removed
// (StartDownload's poller treats that as "vanished").
func (s *Service) GetQueueItem(uuid string) (*QueueItem, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if item, ok := s.queue[uuid]; ok {
		return &item, nil
	}
	return nil, nil
}

// QueueDownload resolves trackURL (a deezer.com track or album link) against
// Deezer, then starts downloading it in the background - StartDownload's
// poller (see trackDownload) picks the resulting uuid's progress up from
// GetQueueItem exactly as it did when a separate deemix-server process ran
// the download, so no caller elsewhere in this package needed to change.
//
// fallbackURL is queued instead if trackURL produces nothing - a whole
// album can fail to resolve while the individual track is fine, and since
// queueing the album at all is our own optimisation rather than what the
// user asked for, falling back gets them the track instead of an error.
func (s *Service) QueueDownload(trackURL, fallbackURL string) (QueuedTrack, error) {
	typ, id, ok := parseTrackOrAlbumURL(trackURL)
	if !ok {
		return QueuedTrack{}, fmt.Errorf("not a deezer track or album URL: %s", trackURL)
	}
	bitrate := s.Settings().MaxBitrate
	key := fmt.Sprintf("%s_%s_%s", typ, id, bitrate)

	if queued := s.queueTrack(key, nil); queued.AlreadyQueued {
		return queued, nil
	}

	switch typ {
	case "track":
		track, err := s.dz.getTrack(id)
		if err != nil {
			if fallbackURL != "" && fallbackURL != trackURL {
				return s.QueueDownload(fallbackURL, "")
			}
			return QueuedTrack{}, fmt.Errorf("deemix could not resolve %s: %w", trackURL, err)
		}
		queued := s.queueTrack(key, &QueueItem{
			Type: "track", ItemID: id, Bitrate: bitrate,
			Status: "inQueue", Title: track.SNG_TITLE, Artist: track.ART_NAME, Size: 1,
		})
		if !queued.AlreadyQueued {
			go s.runTrackDownload(queued.UUID, *track, bitrate)
		}
		return queued, nil

	case "album":
		tracks, err := s.dz.getAlbumTracks(id)
		if err != nil || len(tracks) == 0 {
			if fallbackURL != "" && fallbackURL != trackURL {
				slog.Warn("[Deemix] could not resolve album, retrying with the single track", "albumUrl", trackURL, "fallbackUrl", fallbackURL, "error", err)
				return s.QueueDownload(fallbackURL, "")
			}
			if err == nil {
				err = fmt.Errorf("album has no tracks")
			}
			return QueuedTrack{}, fmt.Errorf("deemix could not resolve %s: %w", trackURL, err)
		}
		title, artist := tracks[0].ALB_TITLE, tracks[0].ART_NAME
		queued := s.queueTrack(key, &QueueItem{
			Type: "album", ItemID: id, Bitrate: bitrate,
			Status: "inQueue", Title: title, Artist: artist, Size: len(tracks),
		})
		if !queued.AlreadyQueued {
			go s.runAlbumDownload(queued.UUID, tracks, bitrate)
		}
		return queued, nil
	}

	return QueuedTrack{}, fmt.Errorf("unsupported deezer URL: %s", trackURL)
}

// AccountStatus checks the Deezer ARL and reports streaming capabilities plus
// download folder settings for external clients such as the Lidarr plugin.
func (s *Service) AccountStatus() AccountStatus {
	settings := s.Settings()
	st := AccountStatus{
		ARLConfigured:      s.ARL() != "",
		DownloadLocation:   settings.DownloadLocation,
		CreateAlbumFolder:  settings.CreateAlbumFolder,
		CreateSingleFolder: settings.CreateSingleFolder,
		MaxBitrate:         settings.MaxBitrate,
	}
	if !st.ARLConfigured {
		st.Error = "Deemix ARL is not configured"
		return st
	}
	canHQ, canLossless, err := s.dz.capabilities()
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.OK = true
	st.CanStreamHQ = canHQ
	st.CanStreamLossless = canLossless
	return st
}

func (s *Service) publicAPIBase() string {
	if s.dz.publicAPIURL != "" {
		return strings.TrimSuffix(s.dz.publicAPIURL, "/")
	}
	return "https://api.deezer.com"
}

// SearchAlbumsCatalog searches Deezer albums for Lidarr's indexer. When ARL is
// configured it prefers Deezer's GW album search (which includes release date
// and duration in one call) and falls back to the public search API.
func (s *Service) SearchAlbumsCatalog(term string, start, limit int) ([]LidarrAlbumResult, int, error) {
	term = strings.TrimSpace(term)
	if start < 0 {
		start = 0
	}
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}
	if term == "" {
		return s.RecentAlbumsCatalog(limit)
	}
	if s.ARL() != "" {
		if hits, total, err := s.dz.searchAlbumsGW(term, start, limit); err == nil && len(hits) > 0 {
			out := make([]LidarrAlbumResult, 0, len(hits))
			for _, h := range hits {
				id := strings.TrimSpace(h.ALB_ID.String())
				if id == "" {
					continue
				}
				relDate := strings.TrimSpace(h.DIGITAL_RELEASE_DATE)
				if relDate == "" || relDate == "0000-00-00" {
					relDate = strings.TrimSpace(h.PHYSICAL_RELEASE_DATE)
				}
				if relDate == "0000-00-00" {
					relDate = ""
				}
				tracks, _ := h.NUMBER_TRACK.Int64()
				dur, _ := h.DURATION.Int64()
				if dur <= 0 && tracks > 0 {
					dur = tracks * 210
				}
				var explicit bool
				if exp := h.EXPLICIT_ALBUM.Ptr(); exp != nil {
					explicit = exp.ExplicitLyrics == 1 || exp.ExplicitLyrics == 4 || exp.ExplicitCover == 1
				}
				out = append(out, LidarrAlbumResult{
					ID:          id,
					Title:       h.ALB_TITLE,
					Artist:      h.ART_NAME,
					Link:        "https://www.deezer.com/album/" + id,
					ReleaseDate: relDate,
					TrackCount:  int(tracks),
					Duration:    int(dur),
					Explicit:    explicit,
					RecordType:  h.TYPE.String(),
				})
			}
			return out, total, nil
		}
	}

	q := url.Values{}
	q.Set("q", term)
	q.Set("index", strconv.Itoa(start))
	q.Set("limit", strconv.Itoa(limit))
	var data struct {
		Data []struct {
			ID             int    `json:"id"`
			Title          string `json:"title"`
			Link           string `json:"link"`
			NbTracks       int    `json:"nb_tracks"`
			RecordType     string `json:"record_type"`
			ExplicitLyrics bool   `json:"explicit_lyrics"`
			Artist         struct {
				Name string `json:"name"`
			} `json:"artist"`
		} `json:"data"`
		Total int `json:"total"`
	}
	if err := publicAPIGet(s.publicAPIBase()+"/search/album?"+q.Encode(), &data); err != nil {
		return nil, 0, err
	}
	out := make([]LidarrAlbumResult, 0, len(data.Data))
	for _, a := range data.Data {
		id := strconv.Itoa(a.ID)
		link := a.Link
		if link == "" {
			link = "https://www.deezer.com/album/" + id
		}
		dur := a.NbTracks * 210
		if dur <= 0 {
			dur = 1800
		}
		out = append(out, LidarrAlbumResult{
			ID:         id,
			Title:      a.Title,
			Artist:     a.Artist.Name,
			Link:       link,
			TrackCount: a.NbTracks,
			Duration:   dur,
			Explicit:   a.ExplicitLyrics,
			RecordType: a.RecordType,
		})
	}
	return out, data.Total, nil
}

// RecentAlbumsCatalog returns chart albums from Deezer for Lidarr RSS sync and
// indexer connection tests.
func (s *Service) RecentAlbumsCatalog(limit int) ([]LidarrAlbumResult, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	var data struct {
		Data []struct {
			ID             int    `json:"id"`
			Title          string `json:"title"`
			Link           string `json:"link"`
			NbTracks       int    `json:"nb_tracks"`
			RecordType     string `json:"record_type"`
			ExplicitLyrics bool   `json:"explicit_lyrics"`
			Artist         struct {
				Name string `json:"name"`
			} `json:"artist"`
		} `json:"data"`
		Total int `json:"total"`
	}
	endpoint := fmt.Sprintf("%s/chart/0/albums?limit=%d", s.publicAPIBase(), limit)
	if err := publicAPIGet(endpoint, &data); err != nil {
		return nil, 0, err
	}
	out := make([]LidarrAlbumResult, 0, len(data.Data))
	for _, a := range data.Data {
		id := strconv.Itoa(a.ID)
		link := a.Link
		if link == "" {
			link = "https://www.deezer.com/album/" + id
		}
		tracks := a.NbTracks
		if tracks <= 0 {
			tracks = 10
		}
		out = append(out, LidarrAlbumResult{
			ID:         id,
			Title:      a.Title,
			Artist:     a.Artist.Name,
			Link:       link,
			TrackCount: tracks,
			Duration:   tracks * 210,
			Explicit:   a.ExplicitLyrics,
			RecordType: a.RecordType,
		})
	}
	total := data.Total
	if total == 0 {
		total = len(out)
	}
	return out, total, nil
}

func normalizeAlbumID(urlOrID string) (string, bool) {
	raw := strings.TrimSpace(urlOrID)
	if raw == "" {
		return "", false
	}
	if _, err := strconv.Atoi(raw); err == nil {
		return raw, true
	}
	typ, id, ok := parseTrackOrAlbumURL(raw)
	if ok && typ == "album" {
		return id, true
	}
	return "", false
}

func normalizeBitrate(raw, fallback string) (string, error) {
	b := strings.TrimSpace(raw)
	if b == "" {
		b = fallback
	}
	switch strings.ToUpper(b) {
	case BitrateFLAC, "FLAC":
		return BitrateFLAC, nil
	case BitrateMP3_320, "MP3_320", "320":
		return BitrateMP3_320, nil
	case BitrateMP3_128, "MP3_128", "128":
		return BitrateMP3_128, nil
	default:
		return "", fmt.Errorf("unsupported bitrate %q (expected 9/FLAC, 3/320, or 1/128)", raw)
	}
}

// QueueAlbumForLidarr queues a Deezer album download at the requested bitrate
// on behalf of the Lidarr plugin, tagging the queue entry so Lidarr sees only
// its own downloads and receives the final album output directory on completion.
func (s *Service) QueueAlbumForLidarr(albumURLOrID, requestedBitrate string) (QueuedTrack, string, error) {
	id, ok := normalizeAlbumID(albumURLOrID)
	if !ok {
		return QueuedTrack{}, "", fmt.Errorf("invalid deezer album url or id: %s", albumURLOrID)
	}
	bitrate, err := normalizeBitrate(requestedBitrate, s.Settings().MaxBitrate)
	if err != nil {
		return QueuedTrack{}, "", err
	}
	key := fmt.Sprintf("lidarr_album_%s_%s", id, bitrate)
	if queued := s.queueTrack(key, nil); queued.AlreadyQueued {
		return queued, bitrate, nil
	}

	tracks, err := s.dz.getAlbumTracks(id)
	if err != nil || len(tracks) == 0 {
		if err == nil {
			err = fmt.Errorf("album has no tracks")
		}
		return QueuedTrack{}, "", fmt.Errorf("deemix could not resolve album %s: %w", id, err)
	}
	title, artist := tracks[0].ALB_TITLE, tracks[0].ART_NAME
	explicit := false
	for _, tr := range tracks {
		if code, _ := tr.EXPLICIT_LYRICS.Int64(); code == 1 {
			explicit = true
			break
		}
	}
	queued := s.queueTrack(key, &QueueItem{
		Source:   "lidarr",
		Type:     "album",
		ItemID:   id,
		Bitrate:  bitrate,
		Explicit: explicit,
		Status:   "inQueue",
		Title:    title,
		Artist:   artist,
		Size:     len(tracks),
	})
	if !queued.AlreadyQueued {
		go s.runAlbumDownload(queued.UUID, tracks, bitrate)
	}
	return queued, bitrate, nil
}

// ListLidarrQueue returns snapshots of downloads queued via QueueAlbumForLidarr.
func (s *Service) ListLidarrQueue() []QueueEntry {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	active := make([]QueueEntry, 0)
	finished := make([]QueueEntry, 0)
	for uuid, item := range s.queue {
		if item.Source != "lidarr" {
			continue
		}
		entry := QueueEntry{UUID: uuid, Item: item, Active: item.active()}
		if len(item.Errors) > 0 {
			entry.Error = item.Errors[0].Message
		}
		if entry.Active {
			active = append(active, entry)
		} else {
			finished = append(finished, entry)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].UUID < active[j].UUID })
	sort.Slice(finished, func(i, j int) bool { return finished[i].UUID < finished[j].UUID })
	return append(active, finished...)
}

// RemoveLidarrDownload cancels an active Lidarr download or removes a finished
// one from the in-memory queue.
func (s *Service) RemoveLidarrDownload(uuid string) bool {
	s.queueMu.Lock()
	item, ok := s.queue[uuid]
	if !ok || item.Source != "lidarr" {
		s.queueMu.Unlock()
		return false
	}
	cancel := s.cancels[uuid]
	delete(s.cancels, uuid)
	if item.active() {
		if s.removed == nil {
			s.removed = map[string]bool{}
		}
		s.removed[uuid] = true
	}
	delete(s.queue, uuid)
	key, _, _ := strings.Cut(uuid, "/")
	if s.activeDownloads[key] == uuid {
		delete(s.activeDownloads, key)
		if len(s.activeDownloads) == 0 && s.downloadsIdle != nil {
			close(s.downloadsIdle)
			s.downloadsIdle = nil
		}
	}
	s.queueMu.Unlock()
	s.QueueChanged.Notify()
	if cancel != nil {
		cancel()
	}
	slog.Info("[Deemix] Removed Lidarr queue item", "component", "deemix", "uuid", uuid, "title", item.Title)
	return true
}

func (s *Service) setQueueOwner(uuid string, userID int64) {
	if userID == 0 {
		return
	}
	s.queueMu.Lock()
	if item, ok := s.queue[uuid]; ok {
		changed := false
		if item.UserID == 0 {
			item.UserID = userID
			changed = true
		}
		if !item.Watchers[userID] {
			watchers := make(map[int64]bool, len(item.Watchers)+1)
			for id := range item.Watchers {
				watchers[id] = true
			}
			watchers[userID] = true
			item.Watchers = watchers
			changed = true
		}
		if changed {
			s.queue[uuid] = item
			s.QueueChanged.Notify()
		}
	}
	s.queueMu.Unlock()
}

// StartDownload is the one entry point for tracking a queued download:
// opens a notification, records the work for startup interruption reporting,
// and starts the progress poller.
func (s *Service) StartDownload(req DownloadRequest) {
	s.setQueueOwner(req.UUID, req.UserID)
	notification := s.notifications.Add(req.UserID, notifications.TypeDeemix, req.Title, req.Detail, notifications.StatusInProgress, nil)
	var missingTrackID *int64
	if req.Reconcile != nil {
		missingTrackID = &req.Reconcile.MissingTrackID
	}
	downloadID, err := db.AddDeemixDownload(s.db, req.UserID, req.UUID, req.Title, req.Detail, missingTrackID)
	if err != nil {
		slog.Error("[Deemix] Failed to persist in-flight download", "error", err, "uuid", req.UUID)
	}
	go s.trackDownload(trackOptions{
		userID: req.UserID, notificationID: notification.ID, uuid: req.UUID,
		checkImmediately: req.AlreadyQueued, reconcile: req.Reconcile, downloadID: downloadID,
	})
}

// ResumeDownloads reports interrupted downloads at startup. The native
// worker runs inside this process, so users must retry interrupted work.
func (s *Service) ResumeDownloads() {
	if loc := s.Settings().DownloadLocation; loc != "" {
		go sweepOrphanedPartFiles(loc, time.Hour)
	}
	rows, err := db.GetActiveDeemixDownloads(s.db, resumeMaxAge)
	if err != nil {
		slog.Error("[Deemix] Failed to read in-flight downloads to resume", "error", err)
		return
	}
	for _, row := range rows {
		if err := db.DeleteDeemixDownload(s.db, row.ID); err != nil {
			slog.Error("[Deemix] Failed to clear interrupted download", "error", err, "id", row.ID)
			continue
		}
		s.notifications.Add(row.UserID, notifications.TypeDeemix, row.Title, "Download interrupted by server restart. Retry from Missing Tracks.", notifications.StatusError, nil)
	}
}

type trackOptions struct {
	userID           int64
	notificationID   string
	uuid             string
	checkImmediately bool
	reconcile        *matching.ReconcileTarget
	downloadID       int64
}

// trackDownload follows one download through the queue and mirrors it into
// its notification until it finishes, fails, or stops making progress for
// too long to be worth waiting for.
func (s *Service) trackDownload(opt trackOptions) {
	defer func() {
		if opt.downloadID != 0 {
			logging.Check(db.DeleteDeemixDownload(s.db, opt.downloadID))
		}
	}()

	// pollMax bounds time without progress, not total time: a Download-all
	// queues many albums behind QueueConcurrency slots, and counting the
	// wait made later jobs report "Timed out" (and skip the Plex scan and
	// playlist insert) while their files were still being written.
	start := time.Now()
	var lastSeen QueueItem
	changed, unsubscribe := s.QueueChanged.Subscribe()
	defer unsubscribe()
	first := true
	for time.Since(start) < pollMax {
		if !(first && opt.checkImmediately) {
			select {
			case <-changed:
				time.Sleep(trackMinGap)
			case <-time.After(pollInterval):
			}
		}
		first = false

		item, err := s.GetQueueItem(opt.uuid)
		if err != nil {
			slog.Warn("[Deemix] Failed to poll queue item, retrying", "error", err, "uuid", opt.uuid)
			continue
		}
		if item == nil {
			slog.Warn("[Deemix] Queue item disappeared before finishing", "uuid", opt.uuid, "userId", opt.userID)
			if opt.reconcile != nil && opt.reconcile.MissingTrackID != 0 {
				s.reconcileDownloadedTrack(opt.userID, opt.notificationID, opt.reconcile, "vanished", "", "")
			} else {
				status, detail := notifications.StatusError, "Disappeared from the deemix queue before finishing"
				s.notifications.Update(opt.userID, opt.notificationID, notifications.Patch{Status: &status, Detail: &detail})
			}
			return
		}
		if item.Status == "completed" {
			slog.Info("[Deemix] Download completed", "component", "deemix", "uuid", opt.uuid, "userId", opt.userID, "title", item.Title, "downloaded", item.Downloaded, "size", item.Size)
			if opt.reconcile != nil && opt.reconcile.MissingTrackID != 0 {
				s.reconcileDownloadedTrack(opt.userID, opt.notificationID, opt.reconcile, "completed", item.Path, item.Title)
			} else {
				if opt.reconcile != nil {
					s.queuePlexScan(*opt.reconcile)
				}
				status, progress := notifications.StatusSuccess, 100
				s.notifications.Update(opt.userID, opt.notificationID, notifications.Patch{Status: &status, Progress: &progress})
			}
			return
		}
		if item.Status == "cancelled" {
			status, detail := notifications.StatusError, "Cancelled"
			s.notifications.Update(opt.userID, opt.notificationID, notifications.Patch{Status: &status, Detail: &detail})
			return
		}
		if item.Status == "failed" || item.Status == "withErrors" {
			errMsg := "Download failed"
			if len(item.Errors) > 0 && item.Errors[0].Message != "" {
				errMsg = item.Errors[0].Message
			}
			slog.Error("[Deemix] Download failed", "uuid", opt.uuid, "userId", opt.userID, "status", item.Status, "error", errMsg)
			if item.Status == "withErrors" && opt.reconcile != nil && item.Downloaded > 0 {
				if opt.reconcile.MissingTrackID == 0 {
					s.queuePlexScan(*opt.reconcile)
				} else {
					// Partial album success may still include the missing track the user
					// asked for; reconcile it into Plex rather than abandoning it.
					s.reconcileDownloadedTrack(opt.userID, opt.notificationID, opt.reconcile, "withErrors", "", "")
					return
				}
			}
			status := notifications.StatusError
			s.notifications.Update(opt.userID, opt.notificationID, notifications.Patch{Status: &status, Detail: &errMsg})
			return
		}
		if item.Status == "inQueue" || item.Status != lastSeen.Status || item.Progress != lastSeen.Progress || item.Downloaded != lastSeen.Downloaded {
			start = time.Now()
		}
		unchanged := item.Status == lastSeen.Status && item.Progress == lastSeen.Progress && item.Downloaded == lastSeen.Downloaded
		lastSeen = *item
		if unchanged {
			continue // some other download moved
		}
		statusWord := "Downloading"
		if item.Status == "inQueue" {
			statusWord = "Queued"
		}
		detail := statusWord
		if item.Size > 1 {
			detail = fmt.Sprintf("%d/%d tracks - %s", item.Downloaded, item.Size, strings.ToLower(statusWord))
		}
		progress := item.Progress
		s.notifications.Update(opt.userID, opt.notificationID, notifications.Patch{Progress: &progress, Detail: &detail})
	}
	slog.Error("[Deemix] Timed out waiting for download to finish", "uuid", opt.uuid, "userId", opt.userID)
	status, detail := notifications.StatusError, "Timed out waiting for deemix"
	s.notifications.Update(opt.userID, opt.notificationID, notifications.Patch{Status: &status, Detail: &detail})
}

// queuePlexScan coalesces closely spaced completions for one library.
func (s *Service) queuePlexScan(reconcile matching.ReconcileTarget) {
	if reconcile.LibraryID == "" {
		return
	}
	key := [2]string{reconcile.ServerURL, reconcile.LibraryID}
	s.scanMu.Lock()
	if s.pendingScans[key] {
		s.scanMu.Unlock()
		return
	}
	s.pendingScans[key] = true
	s.scanMu.Unlock()

	time.AfterFunc(scanDebounce, func() {
		s.scanMu.Lock()
		delete(s.pendingScans, key)
		s.scanMu.Unlock()
		client := plex.NewClient(reconcile.ServerURL, reconcile.PlexToken, "", "Playlist Lab")
		if err := client.ScanLibrary(reconcile.LibraryID, ""); err != nil {
			slog.Warn("[Deemix] Could not trigger a Plex library scan, retrying once", "error", err)
			time.Sleep(5 * time.Second)
			if err2 := client.ScanLibrary(reconcile.LibraryID, ""); err2 != nil {
				slog.Warn("[Deemix] Plex library scan retry failed", "error", err2)
			}
		}
	})
}

// sweepOrphanedPartFiles removes temp files a crash or SIGKILL left behind:
// .playlist-lab-*.part downloads, their .part.tagtmp tag rewrites and
// .playlist-lab-art-* image writes. Every one of them starts .playlist-lab-.
// Files newer than minAge are kept (0 removes all).
func sweepOrphanedPartFiles(root string, minAge time.Duration) {
	cutoff := time.Now().Add(-minAge)
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			logging.Check(err)
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".playlist-lab-") {
			if minAge > 0 {
				if info, ierr := d.Info(); ierr != nil || info.ModTime().After(cutoff) {
					logging.Check(ierr)
					return nil
				}
			}
			if rmErr := os.Remove(path); rmErr == nil {
				slog.Info("[Deemix] Removed orphaned partial download", "path", path)
			}
		}
		return nil
	})
}

// reconcileDownloadedTrack asks Plex to scan, then polls for a match on the
// originally-missing track a few times, inserting it into its playlist as
// soon as it resolves.
func (s *Service) reconcileDownloadedTrack(userID int64, notificationID string, reconcile *matching.ReconcileTarget, outcome, filePath, fileTitle string) {
	label := "Downloaded"
	if outcome == "vanished" {
		label = "Left the deemix queue unfinished"
	}
	waitingDetail := label + " - waiting to check Plex"
	progress := 100
	s.notifications.Update(userID, notificationID, notifications.Patch{Progress: &progress, Detail: &waitingDetail})

	s.queuePlexScan(*reconcile)
	s.reconcileSlots.Acquire()
	defer s.reconcileSlots.Release()
	s.runReconcileAttempts(userID, notificationID, reconcile, label, outcome, s.downloadedFile(filePath, fileTitle))
}

// downloadedFile describes a finished download for reconcile's by-location
// lookup: its path under the download folder, which is what the Plex
// library path ends with when both point at the same storage.
func (s *Service) downloadedFile(path, title string) *matching.DownloadedFile {
	if path == "" || title == "" {
		return nil
	}
	rel, err := filepath.Rel(s.Settings().DownloadLocation, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		logging.Check(err)
		return nil
	}
	return &matching.DownloadedFile{RelPath: filepath.ToSlash(rel), Title: title}
}

func (s *Service) runReconcileAttempts(userID int64, notificationID string, reconcile *matching.ReconcileTarget, label, outcome string, file *matching.DownloadedFile) {
	exhaustedStatus := notifications.StatusSuccess
	if outcome != "completed" {
		exhaustedStatus = notifications.StatusError
	}
	progress := 100
	matching.ReconcileMissingTrack(s.db, s.notifications, matching.ReconcileOptions{
		UserID:          userID,
		NotificationID:  notificationID,
		ReconcileTarget: *reconcile,
		LogPrefix:       "[Deemix]",
		WaitingDetail:   func(a, m int) string { return fmt.Sprintf("%s - waiting for Plex to find it (%d/%d)", label, a, m) },
		AlreadyDetail:   label + " - already matched",
		MatchedDetail:   label + " and matched",
		ExhaustedDetail: label + " - could not auto-match yet, use Retry",
		ExhaustedStatus: exhaustedStatus,
		WaitingProgress: &progress,
		File:            file,
	})
}

// CheckArl verifies the configured ARL still works - Deezer ARLs expire
// every few months, and without a check the only signal used to be a user
// clicking Deemix and getting an error.
func (s *Service) CheckArl() ArlCheckResult {
	arl := s.ARL()
	result := s.ValidateARL(arl)
	s.lastArlMu.Lock()
	if arl == s.ARL() {
		s.lastArlCheck = &result
	}
	s.lastArlMu.Unlock()
	return result
}

func checkARL(client *dzClient) ArlCheckResult {
	if err := client.login(); err != nil {
		return ArlCheckResult{Error: err.Error(), At: time.Now()}
	}
	return ArlCheckResult{OK: true, At: time.Now()}
}

func (s *Service) LastArlCheck() *ArlCheckResult {
	s.lastArlMu.Lock()
	defer s.lastArlMu.Unlock()
	return s.lastArlCheck
}

// CheckArlAndNotifyAdmins checks the ARL and, when it fails, tells every
// admin - the ARL is server-wide config rather than any one user's.
func (s *Service) CheckArlAndNotifyAdmins() {
	// Never set up is not a failure: an instance that doesn't use deemix
	// shouldn't get a "login failed" notice on every start.
	if s.ARL() == "" {
		return
	}
	result := s.CheckArl()
	if result.OK {
		return
	}
	slog.Error("[Deemix] ARL check failed", "error", result.Error)
	adminIDs, err := db.GetAdminUserIDs(s.db)
	if err != nil {
		slog.Error("[Deemix] Failed to list admins for ARL check notice", "error", err)
		return
	}
	for _, adminID := range adminIDs {
		s.notifications.Add(adminID, notifications.TypeDeemix, "Deemix login failed",
			result.Error+". Update the ARL in Settings > Deemix.", notifications.StatusError, nil)
	}
}
