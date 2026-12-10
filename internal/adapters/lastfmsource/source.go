// Package lastfmsource is a SourceAdapter backing the "lastfm" chart-URL
// import - NOT the same thing as the country-chart browsing the charts
// handler does for deezer/apple/spotify. Named lastfmsource (not lastfm)
// to avoid colliding with the internal/services/lastfm package it wraps,
// which this adapter is the only
// caller of chart.gettoptracks/gettopartists/gettoptags for.
package lastfmsource

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/services/lastfm"
)

const serviceName = "lastfm"

// ErrNoTracks is returned when a chart request comes back empty.
var ErrNoTracks = errors.New("failed to fetch Last.fm chart: no tracks returned")

type Source struct{}

func NewSource() *Source { return &Source{} }

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: serviceName, Name: "Last.fm"}
}

// FetchTracks dispatches on chart type: the playlistURLOrID is a last.fm
// chart URL (or just "top-tracks" etc.), and which chart type to fetch is
// inferred from substrings in it.
func (s *Source) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	if err := ctx.Err(); err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	var (
		name   string
		tracks []lastfm.Track
		err    error
	)

	switch {
	case strings.Contains(playlistURLOrID, "top-artists"):
		name = "Last.fm Top Artists"
		var artists []lastfm.Artist
		artists, err = lastfm.GetTopArtistsErr(ctx, 50)
		if err != nil {
			return adapters.PlaylistInfo{}, nil, err
		}
		if len(artists) > 20 {
			artists = artists[:20]
		}
		var lastErr error
		for _, a := range artists {
			if err := ctx.Err(); err != nil {
				return adapters.PlaylistInfo{}, nil, err
			}
			top, aerr := lastfm.GetArtistTopTracksErr(ctx, a.Name, 5)
			if aerr != nil {
				lastErr = aerr
				continue
			}
			if len(top) > 3 {
				top = top[:3]
			}
			for _, t := range top {
				tracks = append(tracks, lastfm.Track{Title: t.Title, Artist: a.Name})
			}
		}
		if len(tracks) == 0 && lastErr != nil {
			return adapters.PlaylistInfo{}, nil, lastErr
		}

	case strings.Contains(playlistURLOrID, "top-tags"):
		name = "Last.fm Top Tags"
		var tags []string
		tags, err = lastfm.GetTopTagsErr(ctx, 10)
		if err != nil {
			return adapters.PlaylistInfo{}, nil, err
		}
		var lastErr error
		for _, tag := range tags {
			if err := ctx.Err(); err != nil {
				return adapters.PlaylistInfo{}, nil, err
			}
			top, terr := lastfm.GetTagTopTracksErr(ctx, tag, 10)
			if terr != nil {
				lastErr = terr
				continue
			}
			tracks = append(tracks, top...)
		}
		if len(tracks) == 0 && lastErr != nil {
			return adapters.PlaylistInfo{}, nil, lastErr
		}

	case strings.Contains(playlistURLOrID, "/tag/"):
		tagName := extractTagName(playlistURLOrID)
		runes := []rune(tagName)
		if len(runes) > 0 {
			name = "Last.fm Top " + strings.ToUpper(string(runes[0])) + string(runes[1:])
		} else {
			name = "Last.fm Top Tag"
		}
		tracks, err = lastfm.GetTagTopTracksErr(ctx, tagName, 100)
		if err != nil {
			return adapters.PlaylistInfo{}, nil, err
		}

	default: // "top-tracks" and any unrecognized URL
		name = "Last.fm Top Tracks"
		tracks, err = lastfm.GetTopTracksErr(ctx, 100)
		if err != nil {
			return adapters.PlaylistInfo{}, nil, err
		}
	}

	if len(tracks) == 0 {
		return adapters.PlaylistInfo{}, nil, ErrNoTracks
	}

	out := make([]adapters.TrackInfo, len(tracks))
	for i, t := range tracks {
		out[i] = adapters.TrackInfo{Title: t.Title, Artist: t.Artist}
	}
	return adapters.PlaylistInfo{ID: "lastfm-chart", Name: name, TrackCount: len(out)}, out, nil
}

// extractTagName pulls the tag from a /tag/(name) URL, falling back to
// "rock".
func extractTagName(rawURL string) string {
	idx := strings.Index(rawURL, "/tag/")
	if idx < 0 {
		return "rock"
	}
	rest := rawURL[idx+len("/tag/"):]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if rest == "" {
		return "rock"
	}
	if decoded, err := url.QueryUnescape(rest); err == nil {
		return decoded
	}
	return rest
}
