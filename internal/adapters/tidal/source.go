package tidal

import (
	"context"
	"regexp"

	"github.com/drevilish/playlist-lab/internal/adapters"
)

// Source reads Tidal playlists. Tidal's web player playlist pages have no
// public unauthenticated read API, so
// this follows the same browser-scrape pattern as apple.Source.
type Source struct{}

func NewSource() *Source { return &Source{} }

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: "tidal", Name: "Tidal"}
}

var tidalPlaylistIDPattern = regexp.MustCompile(`playlist/([a-f0-9-]+)`)

// tidalScrapeJS is evaluated against the rendered playlist page.
const tidalScrapeJS = `(() => {
  const tracks = [];
  let playlistName = '';

  const titleEl = document.querySelector('h1, [data-test="playlist-title"], [class*="PlaylistTitle"]');
  if (titleEl) playlistName = titleEl.textContent.trim() || '';
  if (!playlistName) {
    playlistName = document.title.replace(' - TIDAL', '').replace(' | TIDAL', '').replace(' - Playlist by', '').trim();
  }

  document.querySelectorAll('[data-test="tracklist-row"], [class*="TrackRow"], [class*="track-row"]').forEach(row => {
    const titleEl2 = row.querySelector('[data-test="table-cell-title"] a, [class*="TrackTitle"] a, a[href*="/track/"]');
    const artistEl = row.querySelector('[data-test="table-cell-artist"] a, [class*="ArtistName"] a, a[href*="/artist/"]');
    if (titleEl2 && artistEl) {
      const title = titleEl2.textContent.trim();
      const artist = artistEl.textContent.trim();
      if (title && artist && !tracks.some(t => t.title === title && t.artist === artist)) {
        tracks.push({ title, artist });
      }
    }
  });

  if (tracks.length === 0) {
    document.querySelectorAll('a[href*="/track/"]').forEach(link => {
      const title = link.textContent.trim();
      if (!title || title.length > 250) return;

      const container = link.closest('div, li, tr, article');
      if (container) {
        const artistLink = container.querySelector('a[href*="/artist/"]');
        if (artistLink) {
          const artist = artistLink.textContent.trim();
          if (artist && !tracks.some(t => t.title === title && t.artist === artist)) {
            tracks.push({ title, artist });
          }
        }
      }
    });
  }

  return JSON.stringify({ name: playlistName || 'Tidal Playlist', tracks });
})()`

func (s *Source) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	return adapters.ScrapePlaylist(
		ctx,
		"Tidal Browser",
		playlistURLOrID,
		[]string{"tidal.com", "tidalhifi.com"},
		`[data-test="tracklist-row"], [class*="TrackRow"], a[href*="/track/"]`,
		tidalScrapeJS,
		"tidal-",
		tidalPlaylistIDPattern,
	)
}
