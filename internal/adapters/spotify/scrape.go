package spotify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/browser"
)

var (
	embedBaseURL     = "https://open.spotify.com/embed/playlist/"
	scrapeHTTPClient = &http.Client{Timeout: 20 * time.Second}
	nextDataPattern  = regexp.MustCompile(`(?s)<script[^>]*\bid=["']__NEXT_DATA__["'][^>]*>(.*?)</script>`)
	browserScrapeFn  = scrapeWithBrowser
)

const embedTrackCap = 100

// fetchTracksByScraping reads Spotify's public /embed/playlist/ SSR JSON first
// (fast, no browser, returns up to 100 tracks over plain HTTPS). When embed
// returns fewer than 100 tracks, we already have the full playlist and return
// immediately. When embed hits its 100-track ceiling (or fails/returns 0), we
// scroll the full playlist in the headless browser so playlists with >100
// tracks aren't truncated. A failed browser read is an error, never the
// first 100 tracks: a refresh would delete everything after them.
func fetchTracksByScraping(ctx context.Context, playlistID string) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	embedInfo, embedTracks, rawCount, embedErr := fetchTracksFromEmbed(ctx, playlistID)
	if embedErr == nil && len(embedTracks) > 0 && rawCount < embedTrackCap {
		return embedInfo, embedTracks, nil
	}
	if err := ctx.Err(); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	browserInfo, browserTracks, browserErr := browserScrapeFn(ctx, playlistID)
	if browserErr == nil {
		if browserInfo.CoverURL == "" {
			browserInfo.CoverURL = embedInfo.CoverURL
		}
		if (browserInfo.Name == "" || browserInfo.Name == "Spotify Playlist") && embedInfo.Name != "" {
			browserInfo.Name = embedInfo.Name
		}
		return browserInfo, browserTracks, nil
	}
	return adapters.PlaylistInfo{}, nil, fmt.Errorf("could not read the whole Spotify playlist, please try again: %w", browserErr)
}

func fetchTracksFromEmbed(ctx context.Context, playlistID string) (adapters.PlaylistInfo, []adapters.TrackInfo, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, embedBaseURL+url.PathEscape(playlistID), nil)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, 0, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	resp, err := scrapeHTTPClient.Do(req)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return adapters.PlaylistInfo{}, nil, 0, fmt.Errorf("spotify embed status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return adapters.PlaylistInfo{}, nil, 0, err
	}
	return parseSpotifyEmbedHTML(string(body), playlistID)
}

func parseSpotifyEmbedHTML(html, playlistID string) (adapters.PlaylistInfo, []adapters.TrackInfo, int, error) {
	m := nextDataPattern.FindStringSubmatch(html)
	if len(m) < 2 {
		return adapters.PlaylistInfo{}, nil, 0, fmt.Errorf("spotify embed missing __NEXT_DATA__")
	}
	var payload struct {
		Props struct {
			PageProps struct {
				State struct {
					Data struct {
						Entity struct {
							Name     string `json:"name"`
							CoverArt struct {
								Sources []struct {
									URL string `json:"url"`
								} `json:"sources"`
							} `json:"coverArt"`
							TrackList []struct {
								Title    string `json:"title"`
								Subtitle string `json:"subtitle"`
							} `json:"trackList"`
						} `json:"entity"`
					} `json:"data"`
				} `json:"state"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	if err := json.Unmarshal([]byte(m[1]), &payload); err != nil {
		return adapters.PlaylistInfo{}, nil, 0, fmt.Errorf("decoding spotify embed json: %w", err)
	}
	ent := payload.Props.PageProps.State.Data.Entity
	rawCount := len(ent.TrackList)
	tracks := make([]adapters.TrackInfo, 0, rawCount)
	for _, t := range ent.TrackList {
		title := strings.TrimSpace(strings.ReplaceAll(t.Title, "\u00a0", " "))
		artist := strings.TrimSpace(strings.ReplaceAll(t.Subtitle, "\u00a0", " "))
		if title != "" && artist != "" {
			tracks = append(tracks, adapters.TrackInfo{Title: title, Artist: artist})
		}
	}
	if len(tracks) == 0 {
		return adapters.PlaylistInfo{}, nil, rawCount, fmt.Errorf("spotify embed returned 0 tracks")
	}
	name := strings.TrimSpace(ent.Name)
	if name == "" {
		name = "Spotify Playlist"
	}
	cover := ""
	for _, src := range ent.CoverArt.Sources {
		if src.URL != "" {
			cover = src.URL
			break
		}
	}
	return adapters.PlaylistInfo{
		ID:         "spotify-" + playlistID,
		Name:       name,
		TrackCount: len(tracks),
		CoverURL:   cover,
	}, tracks, rawCount, nil
}

// scrapeWithBrowser walks Spotify's virtualized list in one tab.
func scrapeWithBrowser(ctx context.Context, playlistID string) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	pageURL := "https://open.spotify.com/playlist/" + url.PathEscape(playlistID)
	var raw string
	err := browser.Scrape(ctx, "Spotify Browser", 5*time.Minute, pageURL, []string{"spotify.com", "scdn.co", "spotifycdn.com"},
		func(ctx context.Context, p *browser.Page) error {
			if err := p.WaitSelector(ctx, `a[href*="/track/"]`, 25*time.Second); err != nil {
				return err
			}
			if err := p.Eval(ctx, `window.__plTracks = new Map(); window.__plRows = new Set()`, nil); err != nil {
				return err
			}
			if err := collectPlaylist(ctx, p); err != nil {
				return err
			}
			return p.Eval(ctx, `JSON.stringify(Array.from(window.__plTracks).sort((a, b) => a[0] - b[0]).map(e => e[1]))`, &raw)
		},
	)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	var tracks []adapters.TrackInfo
	if err := json.Unmarshal([]byte(raw), &tracks); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	if err := browser.AssertTracksScraped(len(tracks), "[Spotify Browser]"); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	return adapters.PlaylistInfo{ID: "spotify-" + playlistID, Name: oembedTitle(ctx, pageURL), TrackCount: len(tracks)}, tracks, nil
}

func collectPlaylist(ctx context.Context, p *browser.Page) error {
	type scrollState struct {
		Rows       int
		TotalCount int
		ScrollTop  int
	}
	var prev scrollState
	const maxIterations = 1500
	const maxStable = 40 // 10 seconds without a new row
	for i, stable := 0, 0; i < maxIterations && stable < maxStable; i++ {
		var current scrollState
		if err := p.Eval(ctx, collectTracksJS, &current); err != nil {
			return err
		}
		if current.TotalCount > 0 && current.Rows >= current.TotalCount {
			return nil
		}
		if current == prev {
			stable++
		} else {
			stable = 0
		}
		prev = current
		if err := p.Sleep(ctx, 250*time.Millisecond); err != nil {
			return fmt.Errorf("Spotify playlist did not finish loading: %w", err)
		}
	}
	return fmt.Errorf("only %d of %d rows loaded", prev.Rows, prev.TotalCount)
}

// collectTracksJS reads only the playlist's own grid: the page also has grids
// for the library sidebar and for "Recommended" songs that aren't in the
// playlist. Rows without a track link (local files, episodes) count as loaded.
const collectTracksJS = `(() => {
  const first = document.querySelector('[data-testid="tracklist-row"]');
  const grid = first && first.closest('[role="grid"][aria-rowcount]');
  if (!grid) return {Rows: 0, TotalCount: 0, ScrollTop: 0};
  grid.querySelectorAll('[role="row"][aria-rowindex]').forEach(row => {
    const index = parseInt(row.getAttribute('aria-rowindex'), 10);
    if (!(index > 1) || !row.querySelector('[data-testid="tracklist-row"]')) return; // 1 is the header
    const link = row.querySelector('a[href*="/track/"]');
    if (link) {
      const title = (link.textContent || '').trim();
      const artist = Array.from(row.querySelectorAll('a[href*="/artist/"]'))
        .map(a => (a.textContent || '').trim()).filter(Boolean).join(', ');
      if (title && artist) {
        window.__plTracks.set(index, { title, artist, album: '' });
      }
    }
    window.__plRows.add(index);
  });
  let scroller = first.closest('[data-overlayscrollbars-viewport]') || first.parentElement;
  while (scroller && (scroller.scrollHeight <= scroller.clientHeight || !/auto|scroll/.test(getComputedStyle(scroller).overflowY))) {
    scroller = scroller.parentElement;
  }
  scroller ||= document.scrollingElement;
  const atEnd = scroller.scrollTop + scroller.clientHeight >= scroller.scrollHeight - 2;
  if (!atEnd) scroller.scrollBy(0, Math.max(100, Math.floor(scroller.clientHeight * .75)));
  return {Rows: window.__plRows.size, TotalCount: parseInt(grid.getAttribute('aria-rowcount'), 10) - 1 || 0, ScrollTop: Math.round(scroller.scrollTop)};
})()`

// oembedTitle gets the playlist's display name from Spotify's public,
// unauthenticated oEmbed endpoint - no token needed, so it's tried even
// when every actual API credential path has failed. Falls back to a
// generic name rather than failing the whole import over a missing title.
func oembedTitle(ctx context.Context, pageURL string) string {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://open.spotify.com/oembed?url="+url.QueryEscape(pageURL), nil)
	if err != nil {
		return "Spotify Playlist"
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		logging.Check(err)
		return "Spotify Playlist"
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "Spotify Playlist"
	}
	var data struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&data); err != nil || data.Title == "" {
		logging.Check(err)
		return "Spotify Playlist"
	}
	return data.Title
}
