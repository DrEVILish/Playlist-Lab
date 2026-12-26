// dynamic_collections.go realizes a Dynamic Collection set (Kometa's
// "dynamic_collections" feature - https://kometa.wiki/en/latest/files/dynamic/)
// into real Smart collections: one distinct value of a library facet
// (genre, decade, year, content rating, studio/network, actor, mood, style)
// becomes one ordinary `collections` row with a single matching rule,
// reusing RefreshCollection - the exact same engine a hand-built Smart
// collection already goes through - rather than a parallel membership
// pipeline. Kept deliberately smaller than Kometa's own dynamic_collections:
// no addons/other_name catch-all bucket, no per-key template_variables, no
// remove_prefix/remove_suffix/key_name_override - include/exclude plus a
// <<key_name>> title format covers the common case, and everything else is
// still just a normal collection afterward (rename, delete, re-point its
// own sort title) editable the regular way.
package scheduler

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
	"github.com/drevilish/playlist-lab/internal/services/plex"
)

// filterKeys applies a Dynamic Collection set's include/exclude lists
// (mutually exclusive, same as Kometa's own - include wins if both are
// somehow set). Matching is case-insensitive since a facet value's exact
// casing on the Plex server isn't something a user typing "action" into a
// form should have to get right.
func filterKeys(keys []string, dyn *db.DynamicCollection) []string {
	include := dyn.ParsedInclude()
	if len(include) > 0 {
		want := map[string]bool{}
		for _, k := range include {
			want[strings.ToLower(k)] = true
		}
		out := keys[:0:0]
		for _, k := range keys {
			if want[strings.ToLower(k)] {
				out = append(out, k)
			}
		}
		return out
	}
	exclude := dyn.ParsedExclude()
	if len(exclude) == 0 {
		return keys
	}
	skip := map[string]bool{}
	for _, k := range exclude {
		skip[strings.ToLower(k)] = true
	}
	out := keys[:0:0]
	for _, k := range keys {
		if !skip[strings.ToLower(k)] {
			out = append(out, k)
		}
	}
	return out
}

// titleFor applies the Kometa-style "<<key_name>>" placeholder convention
// - a title format missing
// the placeholder entirely just falls back to the bare key, rather than
// generating every collection under the same literal name.
func titleFor(dyn *db.DynamicCollection, key string) string {
	if !strings.Contains(dyn.TitleFormat, "<<key_name>>") {
		return key
	}
	return strings.ReplaceAll(dyn.TitleFormat, "<<key_name>>", key)
}

func extractItemFacetValues(item plex.Track, facetType string) ([]string, error) {
	extractTags := func(tags []plex.Tag) []string {
		out := make([]string, 0, len(tags))
		for _, t := range tags {
			if t.Tag != "" {
				out = append(out, t.Tag)
			}
		}
		return out
	}
	switch facetType {
	case "genre":
		return extractTags(item.Genre), nil
	case "mood":
		return extractTags(item.Mood), nil
	case "style":
		return extractTags(item.Style), nil
	case "actor":
		return extractTags(item.Role), nil
	case "director":
		return extractTags(item.Director), nil
	case "writer":
		return extractTags(item.Writer), nil
	case "studio":
		s := item.Studio
		if s == "" {
			s = item.ParentStudio
		}
		if s == "" {
			return nil, nil
		}
		return []string{s}, nil
	case "content_rating":
		if item.ContentRating == "" {
			return nil, nil
		}
		return []string{item.ContentRating}, nil
	case "year":
		y := item.Year
		if y == 0 {
			y = item.ParentYear
		}
		if y <= 0 {
			return nil, nil
		}
		return []string{strconv.Itoa(y)}, nil
	case "decade":
		y := item.Year
		if y == 0 {
			y = item.ParentYear
		}
		if y <= 0 {
			return nil, nil
		}
		return []string{strconv.Itoa(y - (y % 10))}, nil
	default:
		return nil, fmt.Errorf("unsupported dynamic collection type %q", facetType)
	}
}

// GenerateDynamicCollections is the "Generate Now" action (and, on the
// same button, every re-run): scans the library once to discover active facet
// keys and item memberships, creates/refreshes matching collections in place,
// then - in "sync" mode - removes stale generated collections.
func GenerateDynamicCollections(sqlDB *sql.DB, client *plex.Client, dyn *db.DynamicCollection, server *db.UserServer, deleteStaleFromPlex bool) (created, refreshed, removed int, errs []error) {
	if _, err := extractItemFacetValues(plex.Track{}, dyn.FacetType); err != nil {
		return 0, 0, 0, []error{err}
	}
	lockKey := taskKey{db: sqlDB, kind: "dynamic_collection", id: dyn.ID}
	if _, loaded := runningTasks.LoadOrStore(lockKey, struct{}{}); loaded {
		return 0, 0, 0, []error{ErrScheduleRunning}
	}
	defer runningTasks.Delete(lockKey)
	targetsByLower := map[string][]string{}
	failedKeys := map[string]bool{}
	var keys []string

	// Plex stores music genre/mood/style on artists and albums rather than
	// tracks, so a single track scan finds no tags; query Plex's facet list
	// and resolve each key server-side instead.
	if dyn.LibraryType == "artist" && (dyn.FacetType == "genre" || dyn.FacetType == "mood" || dyn.FacetType == "style") {
		allKeys, err := client.GetLibraryFacet(dyn.LibrarySectionID, dyn.FacetType)
		if err != nil {
			return 0, 0, 0, []error{err}
		}
		seenKey := map[string]bool{}
		seenItemForKey := map[string]map[string]bool{}
		for _, k := range filterKeys(allKeys, dyn) {
			var opts plex.LibraryFilterOptions
			switch dyn.FacetType {
			case "genre":
				opts.Genres = []string{k}
			case "mood":
				opts.Moods = []string{k}
			case "style":
				opts.Styles = []string{k}
			}
			matched, err := client.SearchLibraryItems(dyn.LibrarySectionID, 10, opts)
			if err != nil {
				failedKeys[strings.ToLower(k)] = true
				errs = append(errs, fmt.Errorf("%s: %w", k, err))
				continue
			}
			if len(matched) == 0 {
				continue
			}
			lower := strings.ToLower(k)
			if !seenKey[lower] {
				seenKey[lower] = true
				seenItemForKey[lower] = map[string]bool{}
				keys = append(keys, k)
			}
			for _, it := range matched {
				if !seenItemForKey[lower][it.RatingKey] {
					seenItemForKey[lower][it.RatingKey] = true
					targetsByLower[lower] = append(targetsByLower[lower], it.RatingKey)
				}
			}
		}
	} else {
		items, err := client.SearchLibraryItems(dyn.LibrarySectionID, itemTypeForLibraryType(dyn.LibraryType), plex.LibraryFilterOptions{})
		if err != nil {
			return 0, 0, 0, []error{err}
		}

		displayKey := map[string]string{}
		seenItemForKey := map[string]map[string]bool{}
		for _, item := range items {
			vals, _ := extractItemFacetValues(item, dyn.FacetType)
			for _, v := range vals {
				lower := strings.ToLower(v)
				if _, ok := displayKey[lower]; !ok {
					displayKey[lower] = v
					seenItemForKey[lower] = map[string]bool{}
				}
				if !seenItemForKey[lower][item.RatingKey] {
					seenItemForKey[lower][item.RatingKey] = true
					targetsByLower[lower] = append(targetsByLower[lower], item.RatingKey)
				}
			}
		}

		keys = make([]string, 0, len(displayKey))
		for _, k := range displayKey {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		keys = filterKeys(keys, dyn)
	}

	existing, err := db.GetGeneratedCollections(sqlDB, dyn.ID)
	if err != nil {
		return 0, 0, 0, []error{err}
	}
	existingByKey := map[string]db.Collection{}
	for _, c := range existing {
		if c.DynamicKey.Valid {
			existingByKey[strings.ToLower(c.DynamicKey.String)] = c
		}
	}

	seen := map[string]bool{}
	for _, key := range keys {
		lowerKey := strings.ToLower(key)
		seen[lowerKey] = true
		title := titleFor(dyn, key)
		targetKeys := targetsByLower[lowerKey]

		if row, ok := existingByKey[lowerKey]; ok {
			if title != row.Name {
				logging.Check(db.UpdateCollection(sqlDB, row.ID, db.CollectionUpdate{Name: &title}))
				row.Name = title
			}
			if _, _, err := refreshCollectionWithTargets(sqlDB, client, &row, server, targetKeys); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				continue
			}
			refreshed++
			continue
		}

		rulesJSON, _ := json.Marshal([]db.Rule{{Field: dyn.FacetType, Operator: "is", Value: key}})
		row, err := db.CreateGeneratedCollection(sqlDB, *dyn, title, "", key, string(rulesJSON))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			continue
		}
		if _, _, err := refreshCollectionWithTargets(sqlDB, client, row, server, targetKeys); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			continue
		}
		created++
	}

	if dyn.SyncMode == "sync" {
		for key, row := range existingByKey {
			if seen[key] || failedKeys[key] {
				continue
			}
			if deleteStaleFromPlex && row.PlexCollectionID.Valid {
				if err := client.DeleteCollection(row.PlexCollectionID.String); err != nil {
					errs = append(errs, fmt.Errorf("deleting stale Plex collection %q: %w", key, err))
					continue
				}
			}
			if err := db.DeleteCollection(sqlDB, row.ID); err != nil {
				errs = append(errs, fmt.Errorf("removing stale %q: %w", key, err))
				continue
			}
			removed++
		}
	}

	return created, refreshed, removed, errs
}
