package adapters

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/drevilish/playlist-lab/internal/services/browser"
)

// ScrapePlaylist runs a standard single-page headless-browser playlist scrape
// (wait for selector, evaluate JSON `{name, tracks:[{title, artist}]}`, verify
// non-empty) shared by adapters without a public read API.
func ScrapePlaylist(ctx context.Context, label, rawURL string, allowedHosts []string, waitSelector, script, idPrefix string, idPattern *regexp.Regexp) (PlaylistInfo, []TrackInfo, error) {
	var raw string
	err := browser.Scrape(ctx, label, browser.DefaultTimeout, rawURL, allowedHosts,
		func(ctx context.Context, p *browser.Page) error {
			if err := p.WaitSelector(ctx, waitSelector, 20*time.Second); err != nil {
				return err
			}
			return p.Eval(ctx, script, &raw)
		},
	)
	if err != nil {
		return PlaylistInfo{}, nil, err
	}

	var parsed struct {
		Name   string `json:"name"`
		Tracks []struct {
			Title  string `json:"title"`
			Artist string `json:"artist"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return PlaylistInfo{}, nil, err
	}
	if err := browser.AssertTracksScraped(len(parsed.Tracks), "["+label+"]"); err != nil {
		return PlaylistInfo{}, nil, err
	}

	tracks := make([]TrackInfo, len(parsed.Tracks))
	for i, t := range parsed.Tracks {
		tracks[i] = TrackInfo{Title: t.Title, Artist: t.Artist}
	}

	playlistID := "unknown"
	if idPattern != nil {
		if m := idPattern.FindStringSubmatch(rawURL); len(m) > 1 {
			playlistID = m[1]
		}
	}
	return PlaylistInfo{
		ID:         idPrefix + playlistID,
		Name:       parsed.Name,
		TrackCount: len(tracks),
	}, tracks, nil
}
