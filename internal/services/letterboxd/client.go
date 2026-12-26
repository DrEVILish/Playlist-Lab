// Package letterboxd reads a public Letterboxd list's items for
// Collections' external list/chart builder. Letterboxd
// has no public API and no id Plex understands natively, so this is a
// two-hop scrape (confirmed live against a real public Letterboxd list and
// a real film page, via the app's existing headless-browser scraper,
// internal/services/browser):
//  1. the list page's poster grid links to each film's own page
//     ("/film/<slug>/") - confirmed live these are plain <a href> links, no
//     data-film-slug attribute (older markup some scrapers assume no
//     longer exists).
//  2. each film's own page embeds a direct link to its TMDb entry
//     (confirmed live: <a href="https://www.themoviedb.org/movie/550/">
//     on Fight Club's page) - that TMDb id is what's actually matched
//     against a Plex library's Guid data, via the same "tmdb://" key
//     tmdb.Client's own items use.
//
// ponytail: this is N+1 page loads (the list page, then one per film), all
// sequential against the app's single shared headless-Chrome instance - a
// 100-item list is on the order of minutes per refresh, not seconds. Bound
// by Limit (small by default) rather than fetched concurrently, since
// browser.Scrape's shared allocator isn't designed for many parallel tabs
// hammering one target site. Upgrade path if this matters: cache each
// film-page resolution by slug (a film's TMDb id never changes) so a
// second collection referencing the same film doesn't re-scrape it.
package letterboxd

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/services/browser"
	"github.com/drevilish/playlist-lab/internal/services/medialist"
)

var (
	filmLinkPattern = regexp.MustCompile(`/film/([a-z0-9-]+)/`)
	tmdbLinkPattern = regexp.MustCompile(`themoviedb\.org/movie/(\d+)`)
)

const listSlugsJS = `(() => {
	const root = document.querySelector('.poster-list, .film-list, #content .section');
	const scope = root || document.querySelector('main') || document;
	const hrefs = Array.from(scope.querySelectorAll('a[href*="/film/"]')).map(a => a.getAttribute('href'));
	return JSON.stringify([...new Set(hrefs)]);
})()`

const filmTMDbLinkJS = `(() => {
	const a = document.querySelector('a[href*="themoviedb.org/movie/"]');
	return a ? a.getAttribute('href') : '';
})()`

// GetListItems fetches a public Letterboxd list's items, resolving each
// film to its TMDb id. listID accepts either a full list URL or the
// "<user>/list/<slug>" path, matching how a user would actually copy it
// out of their browser. limit bounds how many films get resolved (see
// package doc on cost) - defaults to 20 when <= 0, same default as TMDb's
// chart builder.
func GetListItems(ctx context.Context, listURL string, limit int) ([]medialist.Item, error) {
	path := extractListPath(listURL)
	if path == "" {
		return nil, fmt.Errorf("invalid Letterboxd list URL %q", listURL)
	}
	if limit <= 0 {
		limit = 20
	}

	// Letterboxd paginates a list at /page/2/, /page/3/, ... - a plain
	// single-page scrape silently truncated to whatever happened to be on
	// page 1 (confirmed live: a large list returned only 14 films that
	// way). Walk pages until enough slugs are gathered or a page comes back
	// empty (past the end); a later page failing to load (e.g. Letterboxd
	// 404s past the real last page) just stops pagination rather than
	// failing the whole request, since page 1 alone already produced usable
	// results by that point.
	var slugs []string
	seenSlugs := make(map[string]bool, limit)
	for page := 1; len(slugs) < limit && page <= 50; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pageURL := "https://letterboxd.com/" + path + "/"
		if page > 1 {
			pageURL = "https://letterboxd.com/" + path + "/page/" + strconv.Itoa(page) + "/"
		}
		var slugsJSON string
		err := browser.Scrape(ctx, "Letterboxd list", browser.DefaultTimeout, pageURL, []string{"letterboxd.com", "ltrbxd.com", "letterboxdusercontent.com"},
			func(ctx context.Context, p *browser.Page) error {
				if err := p.Sleep(ctx, 2*time.Second); err != nil {
					return err
				}
				return p.Eval(ctx, listSlugsJS, &slugsJSON)
			},
		)
		if err != nil {
			if page == 1 || ctx.Err() != nil {
				return nil, fmt.Errorf("Letterboxd list scrape failed: %w", err)
			}
			break
		}
		pageSlugs := parseFilmSlugs(slugsJSON)
		added := 0
		for _, s := range pageSlugs {
			if !seenSlugs[s] {
				seenSlugs[s] = true
				slugs = append(slugs, s)
				added++
			}
		}
		if added == 0 {
			break
		}
	}
	if len(slugs) == 0 {
		return nil, fmt.Errorf("Letterboxd list %s has no films, or the page structure changed", path)
	}
	if len(slugs) > limit {
		slugs = slugs[:limit]
	}

	// Resolve film pages concurrently (up to 3 tabs) while preserving list order.
	const maxFilmWorkers = 3
	type filmResult struct {
		item medialist.Item
		ok   bool
		err  error
	}
	results := make([]filmResult, len(slugs))
	jobs := make(chan int, len(slugs))
	for i := range slugs {
		jobs <- i
	}
	close(jobs)

	workers := maxFilmWorkers
	if len(slugs) < workers {
		workers = len(slugs)
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := ctx.Err(); err != nil {
					results[idx] = filmResult{err: err}
					continue
				}
				slug := slugs[idx]
				var href string
				err := browser.Scrape(ctx, "Letterboxd film", browser.DefaultTimeout, "https://letterboxd.com/film/"+slug+"/", []string{"letterboxd.com", "ltrbxd.com", "letterboxdusercontent.com"},
					func(ctx context.Context, p *browser.Page) error {
						if err := p.Sleep(ctx, 1*time.Second); err != nil {
							return err
						}
						return p.Eval(ctx, filmTMDbLinkJS, &href)
					},
				)
				if err != nil {
					results[idx] = filmResult{err: err}
					continue
				}
				if href == "" {
					continue
				}
				if m := tmdbLinkPattern.FindStringSubmatch(href); m != nil {
					results[idx] = filmResult{
						item: medialist.Item{GuidKey: "tmdb://" + m[1], MediaType: "movie", Title: slug},
						ok:   true,
					}
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var lastErr error
	out := make([]medialist.Item, 0, len(slugs))
	for _, r := range results {
		if r.err != nil {
			lastErr = r.err
			continue
		}
		if r.ok {
			out = append(out, r.item)
		}
	}
	if len(out) == 0 {
		if lastErr != nil {
			return nil, fmt.Errorf("Letterboxd film scrapes failed: %w", lastErr)
		}
		return nil, fmt.Errorf("Letterboxd list %s yielded no TMDb matches", path)
	}
	return out, nil
}

// parseFilmSlugs turns listSlugsJS's JSON array of "/film/<slug>/" hrefs
// into bare slugs, deduplicated (by the JS side) and order-preserved.
func parseFilmSlugs(hrefsJSON string) []string {
	var hrefs []string
	if err := json.Unmarshal([]byte(hrefsJSON), &hrefs); err != nil {
		return nil
	}
	var slugs []string
	for _, href := range hrefs {
		if m := filmLinkPattern.FindStringSubmatch(href); m != nil {
			slugs = append(slugs, m[1])
		}
	}
	return slugs
}

// extractListPath pulls "<user>/list/<slug>" off a full Letterboxd list
// URL, or passes through a bare path.
func extractListPath(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "https://")
	v = strings.TrimPrefix(v, "http://")
	v = strings.TrimPrefix(v, "www.")
	v = strings.TrimPrefix(v, "letterboxd.com/")
	if i := strings.IndexAny(v, "?#"); i >= 0 {
		v = v[:i]
	}
	v = strings.Trim(v, "/")
	if !strings.Contains(v, "/list/") {
		return ""
	}
	return v
}
