// Package aria reads ARIA chart pages (aria.com.au/charts/...) for the
// "aria" chart-URL import. The chart is server-rendered HTML with one
// c-chart-item__title / c-chart-item__artist pair per entry, so a plain
// HTTP fetch reads it; no headless browser is needed.
package aria

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/services/browser"
)

const serviceName = "aria"

var httpClient = &http.Client{
	Timeout: 20 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !browser.AllowedURL(req.URL.String(), allowedDomains) {
			return fmt.Errorf("refusing redirect to %s", req.URL)
		}
		return nil
	},
}

type Source struct{}

func NewSource() *Source { return &Source{} }

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: serviceName, Name: "ARIA Charts"}
}

var allowedDomains = []string{"aria.com.au", "ariacharts.com.au"}

func (s *Source) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	if !browser.AllowedURL(playlistURLOrID, allowedDomains) {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("not an ARIA chart URL: %s", playlistURLOrID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, playlistURLOrID, nil)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	resp, err := httpClient.Do(req)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("failed to fetch ARIA chart: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("unexpected status %d from ARIA", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("failed to read ARIA chart: %w", err)
	}

	name, tracks, err := parseChart(string(body))
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	playlist := adapters.PlaylistInfo{ID: "aria-" + chartIDFromURL(playlistURLOrID), Name: name, TrackCount: len(tracks)}
	return playlist, tracks, nil
}

var (
	titlePattern   = regexp.MustCompile(`(?s)class="c-chart-item__title"[^>]*>(.*?)</a>`)
	artistPattern  = regexp.MustCompile(`(?s)class="c-chart-item__artist"[^>]*>(.*?)</a>`)
	headingPattern = regexp.MustCompile(`(?s)<h1[^>]*>(.*?)</h1>`)
	tagPattern     = regexp.MustCompile(`<[^>]*>`)
)

// text strips tags and entities and collapses whitespace.
func text(fragment string) string {
	return strings.Join(strings.Fields(html.UnescapeString(tagPattern.ReplaceAllString(fragment, " "))), " ")
}

// parseChart reads the chart name and its entries in rank order.
func parseChart(page string) (string, []adapters.TrackInfo, error) {
	titles := titlePattern.FindAllStringSubmatch(page, -1)
	artists := artistPattern.FindAllStringSubmatch(page, -1)
	if len(titles) != len(artists) {
		return "", nil, fmt.Errorf("[ARIA] found %d titles but %d artists - the page structure may have changed", len(titles), len(artists))
	}
	var tracks []adapters.TrackInfo
	for i := range titles {
		if t, a := text(titles[i][1]), text(artists[i][1]); t != "" && a != "" {
			tracks = append(tracks, adapters.TrackInfo{Title: t, Artist: a})
		}
	}
	if err := browser.AssertTracksScraped(len(tracks), "[ARIA]"); err != nil {
		return "", nil, err
	}
	name := "ARIA Chart"
	if m := headingPattern.FindStringSubmatch(page); m != nil && text(m[1]) != "" {
		name = text(m[1])
	}
	return name, tracks, nil
}

var pathTrimPattern = regexp.MustCompile(`^-+|-+$`)

// chartIDFromURL turns a chart URL's path into an id ("/" -> "-").
func chartIDFromURL(rawURL string) string {
	path := rawURL
	if idx := strings.Index(rawURL, "://"); idx >= 0 {
		rest := rawURL[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			path = rest[slash:]
		} else {
			path = "/"
		}
	}
	if q := strings.IndexByte(path, '?'); q >= 0 {
		path = path[:q]
	}
	id := strings.ReplaceAll(path, "/", "-")
	return pathTrimPattern.ReplaceAllString(id, "")
}
