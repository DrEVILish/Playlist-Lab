// Package scrapers holds the plain-HTTP playlist lookups (Deezer's public
// API, Spotify's Web API) - the pieces that need no headless browser at
// all. The browser-driven pieces (internal/services/browser) live
// per-adapter instead, e.g. internal/adapters/apple/source.go - see that
// package's doc for why Apple Music's own playlist page needs a real DOM.
package scrapers

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/logging"
)

var httpClient = &http.Client{Timeout: 15 * time.Second}

func getJSON(rawURL string, out any) error {
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := httpClient.Get(rawURL)
		if err != nil {
			return err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode != http.StatusOK {
			if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt == 0 {
				time.Sleep(time.Second)
				continue
			}
			return fmt.Errorf("unexpected status %d from %s", resp.StatusCode, rawURL)
		}
		if strings.Contains(rawURL, "api.deezer.com") {
			var dzErr struct {
				Error *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(body, &dzErr) == nil && dzErr.Error != nil && dzErr.Error.Code != 0 {
				if dzErr.Error.Code == 4 && attempt == 0 {
					time.Sleep(time.Second)
					continue
				}
				return fmt.Errorf("deezer api error %d: %s", dzErr.Error.Code, dzErr.Error.Message)
			}
		}
		return json.Unmarshal(body, out)
	}
	return fmt.Errorf("deezer quota exceeded for %s", rawURL)
}

// PopularPlaylist is one playlist returned by DeezerPopularPlaylists/etc.
// Image is a cover-art URL, populated where the source's own response
// already carries one (Deezer's picture_medium, Spotify's images[0].url)
// - empty string if the source has none.
type PopularPlaylist struct {
	Name        string
	URL         string
	Description string
	Count       int
	Image       string
}

var popularCountryNames = map[string]string{
	"US": "USA", "GB": "UK", "CA": "Canada", "AU": "Australia",
	"DE": "Germany", "FR": "France", "ES": "Spain", "IT": "Italy",
	"BR": "Brazil", "MX": "Mexico", "JP": "Japan", "KR": "South Korea",
	"IN": "India", "NL": "Netherlands", "SE": "Sweden", "NO": "Norway",
	"PL": "Poland", "AR": "Argentina", "CL": "Chile", "NZ": "New Zealand",
}

// PopularCountries lists the country codes DeezerPopularPlaylists/
// SpotifyPopularPlaylists accept, for the Import page's country <select>.
var PopularCountries = []string{
	"US", "GB", "CA", "AU", "DE", "FR", "ES", "IT", "BR", "MX",
	"JP", "KR", "IN", "NL", "SE", "NO", "PL", "AR", "CL", "NZ",
}

// PopularCountryName returns the display name for a PopularCountries code.
func PopularCountryName(code string) string {
	if name := popularCountryNames[code]; name != "" {
		return name
	}
	return code
}

type deezerPlaylistEntry struct {
	ID       json.Number `json:"id"`
	Title    string      `json:"title"`
	NbTracks int         `json:"nb_tracks"`
	Picture  string      `json:"picture_medium"`
	User     struct {
		Name string `json:"name"`
	} `json:"user"`
}

// DeezerPopularPlaylists fetches charts, a country search, and a handful
// of genre searches, deduped by playlist ID.
func DeezerPopularPlaylists(country string) []PopularPlaylist {
	name := popularCountryNames[country]
	if name == "" {
		name = country
	}
	seen := map[string]bool{}
	var results []PopularPlaylist

	add := func(p deezerPlaylistEntry) {
		id := p.ID.String()
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		desc := fmt.Sprintf("%d tracks", p.NbTracks)
		if p.User.Name != "" {
			desc = fmt.Sprintf("by %s · %d tracks", p.User.Name, p.NbTracks)
		}
		results = append(results, PopularPlaylist{
			Name: p.Title, URL: "https://www.deezer.com/playlist/" + id,
			Description: desc, Count: p.NbTracks, Image: p.Picture,
		})
	}

	// The chart, the country search and one search per genre, fetched at
	// once (one after another took ~1.4s) and merged in this order.
	queries := []string{
		"https://api.deezer.com/chart/0/playlists?limit=10",
		"https://api.deezer.com/search/playlist?q=" + url.QueryEscape("Top "+name) + "&limit=8",
	}
	for _, genre := range []string{"Pop", "Rock", "Hip Hop", "Electronic", "R&B", "Latin"} {
		queries = append(queries, "https://api.deezer.com/search/playlist?q="+url.QueryEscape(genre+" hits")+"&limit=2")
	}
	pages := make([][]deezerPlaylistEntry, len(queries))
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for i, q := range queries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var res struct {
				Data []deezerPlaylistEntry `json:"data"`
			}
			if err := getJSON(q, &res); err != nil {
				slog.Warn("[Deezer] popular playlist query failed", "url", q, "error", err)
				return
			}
			pages[i] = res.Data
		}()
	}
	wg.Wait()
	for _, page := range pages {
		for _, p := range page {
			add(p)
		}
	}

	return results
}

// SpotifyPopularPlaylists fetches the featured-playlists + toplists-category
// browse endpoints, deduped by ID.
// token is a Client Credentials token (see adapters/spotify.
// GetClientCredentialsToken) - the caller is responsible for obtaining it,
// since that needs DB/config access this package doesn't have.
func SpotifyPopularPlaylists(country, token string) []PopularPlaylist {
	type spotifyPlaylist struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Description  string `json:"description"`
		ExternalURLs struct {
			Spotify string `json:"spotify"`
		} `json:"external_urls"`
		Tracks struct {
			Total int `json:"total"`
		} `json:"tracks"`
		Images []struct {
			URL string `json:"url"`
		} `json:"images"`
	}
	get := func(rawURL string) []spotifyPlaylist {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			return nil
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := httpClient.Do(req)
		if err != nil {
			logging.Check(err)
			return nil
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			slog.Warn("[Spotify] popular playlist query failed", "url", rawURL, "status", resp.StatusCode)
			return nil
		}
		var out struct {
			Playlists struct {
				Items []spotifyPlaylist `json:"items"`
			} `json:"playlists"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&out); err != nil {
			logging.Check(err)
			return nil
		}
		return out.Playlists.Items
	}

	seen := map[string]bool{}
	var results []PopularPlaylist
	add := func(p spotifyPlaylist) {
		if p.ID == "" || seen[p.ID] {
			return
		}
		seen[p.ID] = true
		desc := p.Description
		if desc == "" {
			desc = fmt.Sprintf("%d tracks", p.Tracks.Total)
		}
		playlistURL := p.ExternalURLs.Spotify
		if playlistURL == "" {
			playlistURL = "https://open.spotify.com/playlist/" + p.ID
		}
		image := ""
		if len(p.Images) > 0 {
			image = p.Images[0].URL
		}
		results = append(results, PopularPlaylist{Name: p.Name, URL: playlistURL, Description: desc, Count: p.Tracks.Total, Image: image})
	}

	q := url.Values{"limit": {"20"}}
	if country != "" && !strings.EqualFold(country, "global") {
		q.Set("country", country)
	}
	for _, p := range get("https://api.spotify.com/v1/browse/featured-playlists?" + q.Encode()) {
		add(p)
	}
	q.Set("limit", "50")
	for _, p := range get("https://api.spotify.com/v1/browse/categories/toplists/playlists?" + q.Encode()) {
		add(p)
	}
	return results
}

// SearchDeezerPlaylists runs a free-text playlist-name search against
// Deezer's public, unauthenticated search API - the same endpoint
// DeezerPopularPlaylists already uses for its country/genre lookups, just
// driven by a user-typed query instead of a canned one.
func SearchDeezerPlaylists(query string) []PopularPlaylist {
	var search struct {
		Data []deezerPlaylistEntry `json:"data"`
	}
	q := url.QueryEscape(query)
	if err := getJSON("https://api.deezer.com/search/playlist?q="+q+"&limit=25", &search); err != nil {
		slog.Error("[Deezer] search error", "query", query, "error", err)
		return nil
	}
	out := make([]PopularPlaylist, 0, len(search.Data))
	for _, p := range search.Data {
		id := p.ID.String()
		if id == "" {
			continue
		}
		desc := fmt.Sprintf("%d tracks", p.NbTracks)
		if p.User.Name != "" {
			desc = fmt.Sprintf("by %s · %d tracks", p.User.Name, p.NbTracks)
		}
		out = append(out, PopularPlaylist{
			Name: p.Title, URL: "https://www.deezer.com/playlist/" + id,
			Description: desc, Count: p.NbTracks, Image: p.Picture,
		})
	}
	return out
}
