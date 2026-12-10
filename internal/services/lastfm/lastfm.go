// Package lastfm gives read-only access to Last.fm's
// public chart/tag endpoints, used by the mix-generation "popular tracks
// optimization" path to find popular artists without
// querying the whole Plex library. No API key registration needed - Last.fm
// publishes a public read-only key for exactly this kind of chart data
// (it's not a secret to rotate).
package lastfm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

func scrubURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

const defaultAPIKey = "b25b959554ed76058ac220b7b2e0a026"

var (
	apiBase          = "https://ws.audioscrobbler.com/2.0/"
	apiKeyMu         sync.RWMutex
	configuredAPIKey string
)

// SetAPIKey configures a custom Last.fm API key (e.g. from LASTFM_API_KEY).
// Pass "" to revert to the built-in public fallback key.
func SetAPIKey(key string) {
	apiKeyMu.Lock()
	configuredAPIKey = strings.TrimSpace(key)
	apiKeyMu.Unlock()
}

func currentAPIKey() string {
	apiKeyMu.RLock()
	k := configuredAPIKey
	apiKeyMu.RUnlock()
	if k != "" {
		return k
	}
	return defaultAPIKey
}

// SetAPIBaseForTest overrides apiBase for tests and returns a restore func.
func SetAPIBaseForTest(base string) func() {
	prev := apiBase
	apiBase = base
	return func() { apiBase = prev }
}

// APIError is an explicit {"error": code, "message": ...} response from Last.fm
// (often delivered with HTTP 200).
type APIError struct {
	Code    int
	Message string
}

func (e *APIError) Error() string {
	if e.Code == 33 {
		return "Last.fm API requires a Last.fm Pro API key (error 33: set LASTFM_API_KEY from a Last.fm Pro account)"
	}
	if e.Message != "" {
		return fmt.Sprintf("lastfm api error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("lastfm api error %d", e.Code)
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

type Artist struct {
	Name string `json:"name"`
}

func get(ctx context.Context, params url.Values, out interface{}) error {
	params.Set("api_key", currentAPIKey())
	params.Set("format", "json")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return scrubURLError(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	var apiErr struct {
		Error   int    `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &apiErr) == nil && apiErr.Error != 0 {
		return &APIError{Code: apiErr.Error, Message: apiErr.Message}
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("lastfm api error: status %d", resp.StatusCode)
	}
	return json.Unmarshal(raw, out)
}

type topArtistsResponse struct {
	Artists struct {
		Artist []Artist `json:"artist"`
	} `json:"artists"`
}

// GetTopArtistsErr queries chart.gettopartists and returns any Last.fm API error.
func GetTopArtistsErr(ctx context.Context, limit int) ([]Artist, error) {
	if limit <= 0 {
		limit = 50
	}
	params := url.Values{"method": {"chart.gettopartists"}, "limit": {fmt.Sprint(limit)}}
	var resp topArtistsResponse
	if err := get(ctx, params, &resp); err != nil {
		return nil, err
	}
	return resp.Artists.Artist, nil
}

// Track is one track from the Last.fm chart endpoints.
type Track struct {
	Title  string
	Artist string
}

type rawTrack struct {
	Name   string `json:"name"`
	Artist struct {
		Name string `json:"name"`
	} `json:"artist"`
}

func (t rawTrack) toTrack() Track {
	title, artist := t.Name, t.Artist.Name
	if title == "" {
		title = "Unknown Track"
	}
	if artist == "" {
		artist = "Unknown Artist"
	}
	return Track{Title: title, Artist: artist}
}

// GetTopTracksErr queries chart.gettoptracks and returns any Last.fm API error.
func GetTopTracksErr(ctx context.Context, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 100
	}
	var resp struct {
		Tracks struct {
			Track []rawTrack `json:"track"`
		} `json:"tracks"`
	}
	params := url.Values{"method": {"chart.gettoptracks"}, "limit": {fmt.Sprint(limit)}}
	if err := get(ctx, params, &resp); err != nil {
		return nil, err
	}
	out := make([]Track, 0, len(resp.Tracks.Track))
	for _, t := range resp.Tracks.Track {
		out = append(out, t.toTrack())
	}
	return out, nil
}

// GetArtistTopTracksErr queries artist.gettoptracks and returns any Last.fm API error.
func GetArtistTopTracksErr(ctx context.Context, artist string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 5
	}
	var resp struct {
		TopTracks struct {
			Track []rawTrack `json:"track"`
		} `json:"toptracks"`
	}
	params := url.Values{"method": {"artist.gettoptracks"}, "artist": {artist}, "limit": {fmt.Sprint(limit)}}
	if err := get(ctx, params, &resp); err != nil {
		return nil, err
	}
	out := make([]Track, 0, len(resp.TopTracks.Track))
	for _, t := range resp.TopTracks.Track {
		out = append(out, t.toTrack())
	}
	return out, nil
}

// GetTopTagsErr queries chart.gettoptags and returns any Last.fm API error.
func GetTopTagsErr(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 10
	}
	var resp struct {
		Tags struct {
			Tag []struct {
				Name string `json:"name"`
			} `json:"tag"`
		} `json:"tags"`
	}
	params := url.Values{"method": {"chart.gettoptags"}, "limit": {fmt.Sprint(limit)}}
	if err := get(ctx, params, &resp); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(resp.Tags.Tag))
	for _, t := range resp.Tags.Tag {
		out = append(out, t.Name)
	}
	return out, nil
}

// GetTagTopTracksErr queries tag.gettoptracks and returns any Last.fm API error.
func GetTagTopTracksErr(ctx context.Context, tag string, limit int) ([]Track, error) {
	if limit <= 0 {
		limit = 10
	}
	var resp struct {
		Tracks struct {
			Track []rawTrack `json:"track"`
		} `json:"tracks"`
	}
	params := url.Values{"method": {"tag.gettoptracks"}, "tag": {tag}, "limit": {fmt.Sprint(limit)}}
	if err := get(ctx, params, &resp); err != nil {
		return nil, err
	}
	out := make([]Track, 0, len(resp.Tracks.Track))
	for _, t := range resp.Tracks.Track {
		out = append(out, t.toTrack())
	}
	return out, nil
}
