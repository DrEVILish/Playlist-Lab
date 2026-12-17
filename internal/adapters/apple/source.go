package apple

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/services/browser"
)

// Source reads Apple Music playlists. Apple Music's web player has no
// public unauthenticated playlist-read API,
// so reading a public playlist page extracts the embedded SSR JSON
// (serialized-server-data) first over HTTPS and falls back to a headless
// browser when needed.
type Source struct {
	httpClient *http.Client
}

func newAppleHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if !browser.AllowedURL(req.URL.String(), []string{"apple.com"}) {
				return fmt.Errorf("blocked redirect to disallowed Apple Music URL")
			}
			return nil
		},
	}
}

func NewSource() *Source {
	return &Source{httpClient: newAppleHTTPClient()}
}

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: "apple", Name: "Apple Music"}
}

var (
	applePlaylistIDPattern = regexp.MustCompile(`playlist/[^/]+/(pl\.[a-zA-Z0-9-]+)`)
	appleSSRPattern        = regexp.MustCompile(`(?s)<script[^>]*\bid=["']serialized-server-data["'][^>]*>(.*?)</script>`)
)

// scrapedPlaylist is the shape scrapeJS returns.
type scrapedPlaylist struct {
	Name   string `json:"name"`
	Tracks []struct {
		Title  string `json:"title"`
		Artist string `json:"artist"`
	} `json:"tracks"`
	CoverURL string `json:"coverUrl"`
}

// scrapeJS is evaluated against the rendered page.
const scrapeJS = `(() => {
  const tracks = [];
  let playlistName = document.title.replace(' - Apple Music', '').trim() || 'Apple Music Playlist';
  let coverUrl = '';

  const headerEl = document.querySelector('h1, [class*="playlist-name"], [class*="PlaylistHeader"]');
  if (headerEl) playlistName = headerEl.textContent.trim() || playlistName;

  const pickFromSrcset = (srcset) => {
    if (!srcset || !srcset.includes('mzstatic.com')) return '';
    const parts = srcset.split(',').map(s => s.trim());
    const last = parts[parts.length - 1];
    return last.split(' ')[0].replace(/\/\d+x\d+/, '/600x600');
  };

  for (const picture of document.querySelectorAll('picture')) {
    for (const source of picture.querySelectorAll('source')) {
      coverUrl = pickFromSrcset(source.getAttribute('srcset') || '');
      if (coverUrl) break;
    }
    if (coverUrl) break;
  }
  if (!coverUrl) {
    for (const source of document.querySelectorAll('source')) {
      coverUrl = pickFromSrcset(source.getAttribute('srcset') || '');
      if (coverUrl) break;
    }
  }
  if (!coverUrl) {
    for (const img of document.querySelectorAll('img')) {
      coverUrl = pickFromSrcset(img.getAttribute('srcset') || '');
      if (coverUrl) break;
    }
  }
  if (!coverUrl) {
    for (const img of document.querySelectorAll('img')) {
      const src = img.getAttribute('src') || '';
      if (src.includes('mzstatic.com') && !src.includes('1x1.gif') && !src.includes('placeholder')) {
        coverUrl = src.replace(/\/\d+x\d+/, '/600x600');
        break;
      }
    }
  }

  const rowSelectors = [
    '[data-testid="track-row"]', '.songs-list-row', '.song-name-wrapper',
    '[class*="TrackRow"]', '[class*="song-list"] li', '.tracklist-item', 'div[role="row"]',
  ];
  let items = null;
  for (const sel of rowSelectors) {
    const found = document.querySelectorAll(sel);
    if (found.length > 0) { items = found; break; }
  }

  const titleSelectors = ['[data-testid="track-title"]', '.songs-list-row__song-name', '.song-name', '[class*="TrackTitle"]', '[class*="song-name"]', 'a[href*="/song/"]'];
  const artistSelectors = ['[data-testid="track-subtitle"]', '.songs-list-row__by-line', '.song-artist', '[class*="TrackArtist"]', '[class*="artist"]', 'a[href*="/artist/"]'];

  if (items) {
    items.forEach(item => {
      let title = '', artist = '';
      for (const sel of titleSelectors) {
        const el = item.querySelector(sel);
        if (el && el.textContent.trim()) { title = el.textContent.trim(); break; }
      }
      for (const sel of artistSelectors) {
        const el = item.querySelector(sel);
        if (el && el.textContent.trim()) { artist = el.textContent.trim(); break; }
      }
      if (title && artist) tracks.push({ title, artist });
    });
  }

  return JSON.stringify({ name: playlistName, tracks, coverUrl });
})()`

type appleSSREntry struct {
	Data struct {
		Sections []struct {
			ItemKind string            `json:"itemKind"`
			Items    []json.RawMessage `json:"items"`
		} `json:"sections"`
	} `json:"data"`
}

func (s *Source) fetchFromSSR(ctx context.Context, pageURL string) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	if !browser.AllowedURL(pageURL, []string{"apple.com"}) {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("Apple Music requires an HTTPS URL on apple.com")
	}
	client := s.httpClient
	if client == nil {
		client = newAppleHTTPClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := client.Do(req)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("Apple Music status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	return parseAppleSSRHTML(string(body), pageURL)
}

func parseAppleSSRHTML(html, pageURL string) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	m := appleSSRPattern.FindStringSubmatch(html)
	if len(m) < 2 {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("Apple Music page missing serialized-server-data")
	}
	rawJSON := strings.TrimSpace(m[1])
	var entries []appleSSREntry
	if strings.HasPrefix(rawJSON, "[") {
		if err := json.Unmarshal([]byte(rawJSON), &entries); err != nil {
			return adapters.PlaylistInfo{}, nil, fmt.Errorf("decoding Apple Music SSR array: %w", err)
		}
	} else {
		var wrapper struct {
			Data []appleSSREntry `json:"data"`
		}
		if err := json.Unmarshal([]byte(rawJSON), &wrapper); err != nil {
			return adapters.PlaylistInfo{}, nil, fmt.Errorf("decoding Apple Music SSR data: %w", err)
		}
		entries = wrapper.Data
	}

	name := "Apple Music Playlist"
	coverURL := ""
	var tracks []adapters.TrackInfo

	for _, entry := range entries {
		for _, sec := range entry.Data.Sections {
			switch sec.ItemKind {
			case "containerDetailHeaderLockup":
				if len(sec.Items) == 0 {
					continue
				}
				var hdr struct {
					Title   string `json:"title"`
					Artwork struct {
						Dictionary struct {
							URL string `json:"url"`
						} `json:"dictionary"`
					} `json:"artwork"`
				}
				if json.Unmarshal(sec.Items[0], &hdr) == nil {
					if t := strings.TrimSpace(hdr.Title); t != "" {
						name = t
					}
					if u := hdr.Artwork.Dictionary.URL; strings.Contains(u, "mzstatic.com") {
						u = strings.ReplaceAll(u, "{w}", "600")
						u = strings.ReplaceAll(u, "{h}", "600")
						u = strings.ReplaceAll(u, "{f}", "jpg")
						coverURL = u
					}
				}
			case "trackLockup":
				for _, rawItem := range sec.Items {
					var tr struct {
						Title         string `json:"title"`
						ArtistName    string `json:"artistName"`
						TertiaryLinks []struct {
							Title string `json:"title"`
						} `json:"tertiaryLinks"`
					}
					if json.Unmarshal(rawItem, &tr) != nil {
						continue
					}
					title := strings.TrimSpace(tr.Title)
					artist := strings.TrimSpace(tr.ArtistName)
					if title == "" || artist == "" {
						continue
					}
					album := ""
					if len(tr.TertiaryLinks) > 0 {
						album = strings.TrimSpace(tr.TertiaryLinks[0].Title)
					}
					tracks = append(tracks, adapters.TrackInfo{
						Title:  title,
						Artist: artist,
						Album:  album,
					})
				}
			}
		}
	}

	if len(tracks) == 0 {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("Apple Music SSR data contained 0 tracks")
	}

	playlistID := "unknown"
	if idMatch := applePlaylistIDPattern.FindStringSubmatch(pageURL); idMatch != nil {
		playlistID = idMatch[1]
	}
	return adapters.PlaylistInfo{
		ID:         "apple-" + playlistID,
		Name:       name,
		TrackCount: len(tracks),
		CoverURL:   coverURL,
	}, tracks, nil
}

func (s *Source) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	if !browser.AllowedURL(playlistURLOrID, []string{"apple.com"}) {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("Apple Music Browser requires an HTTPS URL on apple.com")
	}
	if info, tracks, err := s.fetchFromSSR(ctx, playlistURLOrID); err == nil && len(tracks) > 0 {
		return info, tracks, nil
	}
	if err := ctx.Err(); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	var raw string
	err := browser.Scrape(ctx, "Apple Music Browser", browser.DefaultTimeout, playlistURLOrID, []string{"apple.com", "mzstatic.com"},
		func(ctx context.Context, p *browser.Page) error {
			if err := p.WaitSelector(ctx, `[data-testid="track-row"], .songs-list-row, a[href*="/song/"]`, 30*time.Second); err != nil {
				return err
			}
			return p.Eval(ctx, scrapeJS, &raw)
		},
	)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	var parsed scrapedPlaylist
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	if err := browser.AssertTracksScraped(len(parsed.Tracks), "[Apple Music Browser]"); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	tracks := make([]adapters.TrackInfo, 0, len(parsed.Tracks))
	for _, t := range parsed.Tracks {
		tracks = append(tracks, adapters.TrackInfo{Title: t.Title, Artist: t.Artist})
	}

	playlistID := "unknown"
	if m := applePlaylistIDPattern.FindStringSubmatch(playlistURLOrID); m != nil {
		playlistID = m[1]
	}

	return adapters.PlaylistInfo{
		ID:         "apple-" + playlistID,
		Name:       parsed.Name,
		TrackCount: len(tracks),
		CoverURL:   parsed.CoverURL,
	}, tracks, nil
}
