// Package musicbrainz queries the public MusicBrainz WS/2 API (with SQLite
// caching and a 1 req/sec rate limit) to determine whether a recording (by
// ISRC or MusicBrainz Recording MBID) is a live performance.
package musicbrainz

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
)

const (
	defaultAPIBase  = "https://musicbrainz.org/ws/2"
	defaultInterval = 1100 * time.Millisecond
	cacheTTL        = 90 * 24 * time.Hour
	maxBodyBytes    = 2 << 20
)

var liveDisambiguationPattern = regexp.MustCompile(`(?i)\b(live|in concert|unplugged)\b`)

type Client struct {
	db          *sql.DB
	userAgent   string
	apiBase     string
	minInterval time.Duration
	httpClient  *http.Client

	rateMu  sync.Mutex
	lastReq time.Time
}

func New(sqlDB *sql.DB, appVersion string) *Client {
	if appVersion == "" {
		appVersion = "dev"
	}
	return &Client{
		db:          sqlDB,
		userAgent:   "Playlist-Lab/" + appVersion + " (https://github.com/DrEVILish/Playlist-Lab)",
		apiBase:     defaultAPIBase,
		minInterval: defaultInterval,
		httpClient:  &http.Client{Timeout: 10 * time.Second},
	}
}

type mbRecording struct {
	Disambiguation string `json:"disambiguation"`
	Releases       []struct {
		ReleaseGroup *struct {
			SecondaryTypes []string `json:"secondary-types"`
		} `json:"release-group"`
	} `json:"releases"`
}

func classifyRecording(rec mbRecording) bool {
	if liveDisambiguationPattern.MatchString(rec.Disambiguation) {
		return true
	}
	sawReleaseGroup := false
	for _, rel := range rec.Releases {
		if rel.ReleaseGroup == nil {
			continue
		}
		sawReleaseGroup = true
		relIsLive := false
		for _, st := range rel.ReleaseGroup.SecondaryTypes {
			if strings.EqualFold(st, "Live") {
				relIsLive = true
				break
			}
		}
		if !relIsLive {
			// Appears on at least one non-Live release group (e.g., studio album).
			return false
		}
	}
	return sawReleaseGroup
}

// IsLiveByISRC reports whether MusicBrainz classifies the recording for isrc
// as a live performance. Results are cached in SQLite; transient errors return
// (false, false) without caching.
func (c *Client) IsLiveByISRC(ctx context.Context, isrc string) (isLive bool, found bool) {
	isrc = strings.ToUpper(strings.TrimSpace(isrc))
	if isrc == "" {
		return false, false
	}
	return c.lookup(ctx, "isrc:"+isrc, "/isrc/"+url.PathEscape(isrc), func(body []byte) (bool, bool) {
		var resp struct {
			Recordings []mbRecording `json:"recordings"`
		}
		if err := json.Unmarshal(body, &resp); err != nil || len(resp.Recordings) == 0 {
			logging.Check(err)
			return false, false
		}
		for _, rec := range resp.Recordings {
			if !classifyRecording(rec) {
				return false, true
			}
		}
		return true, true
	})
}

// IsLiveByMBID reports whether MusicBrainz classifies the recording with the
// given Recording MBID as a live performance.
func (c *Client) IsLiveByMBID(ctx context.Context, mbid string) (isLive bool, found bool) {
	mbid = strings.ToLower(strings.TrimSpace(mbid))
	if mbid == "" {
		return false, false
	}
	return c.lookup(ctx, "mbid:"+mbid, "/recording/"+url.PathEscape(mbid), func(body []byte) (bool, bool) {
		var rec mbRecording
		if err := json.Unmarshal(body, &rec); err != nil {
			logging.Check(err)
			return false, false
		}
		return classifyRecording(rec), true
	})
}

// lookup fetches path (cached under cacheKey) and classifies its body with
// parse, which reports (isLive, ok); a 404 is cached as not found, and
// transient errors or unparseable bodies return (false, false) uncached.
func (c *Client) lookup(ctx context.Context, cacheKey, path string, parse func([]byte) (bool, bool)) (isLive bool, found bool) {
	if entry, ok := c.lookupCache(cacheKey); ok {
		return entry.IsLive, entry.Found
	}

	body, status, err := c.fetch(ctx, c.apiBase+path+"?inc=releases+release-groups&fmt=json")
	if err != nil {
		slog.Debug("[MusicBrainz] lookup failed", "key", cacheKey, "error", err)
		return false, false
	}
	if status == http.StatusNotFound {
		c.saveCache(cacheKey, false, false)
		return false, false
	}
	if status != http.StatusOK {
		return false, false
	}
	live, ok := parse(body)
	if !ok {
		return false, false
	}
	c.saveCache(cacheKey, live, true)
	return live, true
}

func (c *Client) lookupCache(key string) (*db.MusicBrainzCacheEntry, bool) {
	if c.db == nil {
		return nil, false
	}
	entry, err := db.GetMusicBrainzCache(c.db, key)
	if err != nil || entry == nil {
		logging.Check(err)
		return nil, false
	}
	if time.Since(time.Unix(entry.CheckedAt, 0)) > cacheTTL {
		return nil, false
	}
	return entry, true
}

func (c *Client) saveCache(key string, isLive, found bool) {
	if c.db == nil {
		return
	}
	logging.Check(db.SaveMusicBrainzCache(c.db, key, isLive, found))
}

func (c *Client) fetch(ctx context.Context, endpoint string) ([]byte, int, error) {
	if c.minInterval > 0 {
		c.rateMu.Lock()
		wait := c.minInterval - time.Since(c.lastReq)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				c.rateMu.Unlock()
				return nil, 0, ctx.Err()
			case <-timer.C:
			}
		}
		c.lastReq = time.Now()
		c.rateMu.Unlock()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}
