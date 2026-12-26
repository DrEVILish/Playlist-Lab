// Package letterboxd reads a public Letterboxd list's items for
// Collections' external list/chart builder. Letterboxd
// has no public API and no id Plex understands natively, so this is a
// two-hop scrape (confirmed live against a real public Letterboxd list and
// a real film page, via the app's existing headless-browser scraper,
// internal/services/browser):
//  1. every poster on the list page carries its film's slug in a
//     data-item-slug attribute (confirmed live).
//  2. each film's own page embeds a direct link to its TMDb entry
//     (confirmed live: <a href="https://www.themoviedb.org/movie/550/">
//     on Fight Club's page) - that TMDb id is what's actually matched
//     against a Plex library's Guid data, via the same "tmdb://" key
//     tmdb.Client's own items use.
//
// ponytail: this is N+1 page loads (the list page, then one per film, up to 3
// at a time) against the app's single headless browser - a 100-item list is on
// the order of minutes per refresh, not seconds. Upgrade path if this matters:
// cache each film-page resolution by slug (a film's TMDb id never changes) so
// a second collection referencing the same film doesn't re-scrape it.
package letterboxd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/browser"
	"github.com/drevilish/playlist-lab/internal/services/medialist"
)

var (
	filmLinkPattern = regexp.MustCompile(`/film/([a-z0-9-]+)/`)
	tmdbLinkPattern = regexp.MustCompile(`themoviedb\.org/movie/(\d+)`)
)

// The slugs come from the attribute every poster has. Plain film links would
// miss posters that haven't finished loading, and pick up films mentioned in
// the list's description. "end" means a page past the last one: an empty list
// page, or "Not Found".
const listSlugsJS = `(() => {
	const slugs = Array.from(document.querySelectorAll('[data-item-slug]')).map(e => '/film/' + e.getAttribute('data-item-slug') + '/');
	if (!slugs.length && /not found|a list of films by/i.test(document.title)) return 'end';
	return JSON.stringify([...new Set(slugs)]);
})()`

// Every loaded film page has a TMDb link; TV entries just don't have a movie
// one. No link at all means the page isn't the film's.
const filmTMDbLinkJS = `(() => {
	const a = document.querySelector('a[href*="themoviedb.org/movie/"]') || document.querySelector('a[href*="themoviedb.org/"]');
	return a ? a.getAttribute('href') : '';
})()`

// browserScrape is a variable so tests can run without a browser.
var browserScrape = browser.Scrape

// scrapePage retries once, so one slow film page doesn't fail a long list.
func scrapePage(ctx context.Context, label string, timeout time.Duration, pageURL string, domains []string, fn func(context.Context, *browser.Page) error) error {
	err := browserScrape(ctx, label, timeout, pageURL, domains, fn)
	if err != nil && ctx.Err() == nil {
		err = browserScrape(ctx, label, timeout, pageURL, domains, fn)
	}
	return err
}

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
	// empty (past the end). A page that fails to load fails the whole request:
	// a collection sync removes every film missing from this result.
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
		err := scrapePage(ctx, "Letterboxd list", browser.DefaultTimeout, pageURL, []string{"letterboxd.com", "ltrbxd.com", "letterboxdusercontent.com"},
			func(ctx context.Context, p *browser.Page) error {
				if err := p.Sleep(ctx, 2*time.Second); err != nil {
					return err
				}
				return p.Eval(ctx, listSlugsJS, &slugsJSON)
			},
		)
		if err != nil {
			return nil, fmt.Errorf("Letterboxd list page %d failed to load: %w", page, err)
		}
		if slugsJSON == "end" {
			break
		}
		pageSlugs := parseFilmSlugs(slugsJSON)
		if len(pageSlugs) == 0 {
			return nil, fmt.Errorf("Letterboxd list page %d had no films on it", page)
		}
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
	filmCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := filmCtx.Err(); err != nil {
					results[idx] = filmResult{err: err}
					continue
				}
				slug := slugs[idx]
				var href string
				err := scrapePage(filmCtx, "Letterboxd film", browser.DefaultTimeout, "https://letterboxd.com/film/"+slug+"/", []string{"letterboxd.com", "ltrbxd.com", "letterboxdusercontent.com"},
					func(ctx context.Context, p *browser.Page) error {
						if err := p.Sleep(ctx, 1*time.Second); err != nil {
							return err
						}
						return p.Eval(ctx, filmTMDbLinkJS, &href)
					},
				)
				if err != nil {
					results[idx] = filmResult{err: err}
					cancel()
					continue
				}
				if href == "" {
					results[idx] = filmResult{err: errors.New("no TMDb link on the page")}
					cancel()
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

	out := make([]medialist.Item, 0, len(slugs))
	var firstErr error
	var firstErrSlug string
	for i, r := range results {
		if r.err != nil {
			if !errors.Is(r.err, context.Canceled) {
				return nil, fmt.Errorf("Letterboxd film %q failed to load: %w", slugs[i], r.err)
			}
			if firstErr == nil {
				firstErr, firstErrSlug = r.err, slugs[i]
			}
			continue
		}
		if r.ok {
			out = append(out, r.item)
		}
	}
	if firstErr != nil {
		return nil, fmt.Errorf("Letterboxd film %q failed to load: %w", firstErrSlug, firstErr)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("Letterboxd list %s yielded no TMDb matches", path)
	}
	return out, nil
}

// parseFilmSlugs turns listSlugsJS's JSON array of "/film/<slug>/" hrefs
// into bare slugs, deduplicated (by the JS side) and order-preserved.
func parseFilmSlugs(hrefsJSON string) []string {
	var hrefs []string
	if err := json.Unmarshal([]byte(hrefsJSON), &hrefs); err != nil {
		logging.Check(err)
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
	parts := strings.Split(v, "/")
	if len(parts) < 3 || parts[0] == "" || parts[1] != "list" || parts[2] == "" {
		return ""
	}
	return parts[0] + "/list/" + parts[2]
}
