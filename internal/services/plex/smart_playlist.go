package plex

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// SmartRule is one filter condition in a native Plex smart playlist.
type SmartRule struct {
	Field string
	Op    string
	Value string
}

// SmartPlaylistSpec defines a native Plex audio smart playlist (smart=1),
// matching the rule builder in Plex Web and Plexamp.
type SmartPlaylistSpec struct {
	Title     string
	MatchMode string // "all" (AND) or "any" (OR)
	Sort      string // Plex sort key (e.g. "random", "addedAt:desc")
	Limit     int    // 0 = unlimited
	Rules     []SmartRule
}

var allowedSmartFields = map[string]string{
	"track.title":      "string",
	"artist.title":     "string",
	"album.title":      "string",
	"artist.genre":     "tag",
	"album.genre":      "tag",
	"track.mood":       "tag",
	"album.mood":       "tag",
	"album.year":       "int",
	"track.userRating": "rating",
	"track.viewCount":  "int",
	"track.skipCount":  "int",
	"track.lastViewedAt": "date",
	"track.addedAt":    "date",
	"track.audioCodec": "tag",
	"artist.country":   "tag",
	"album.collection": "tag",
}

var allowedSmartSorts = map[string]bool{
	"":                     true,
	"random":               true,
	"titleSort:asc":        true,
	"artist.titleSort:asc": true,
	"addedAt:desc":         true,
	"addedAt:asc":          true,
	"lastViewedAt:desc":    true,
	"lastViewedAt:asc":     true,
	"viewCount:desc":       true,
	"viewCount:asc":        true,
	"userRating:desc":      true,
	"parentYear:desc":      true,
	"parentYear:asc":       true,
}

var relativeDateRe = regexp.MustCompile(`^-?\d+[hdwmy]$`)

// BuildSmartPlaylistPath builds the /library/sections/<id>/all?type=10&...
// relative Plex path for a smart audio playlist.
func BuildSmartPlaylistPath(libraryID string, spec SmartPlaylistSpec) (string, error) {
	if strings.TrimSpace(libraryID) == "" {
		return "", fmt.Errorf("library ID is required")
	}
	if !allowedSmartSorts[spec.Sort] {
		return "", fmt.Errorf("unsupported sort order: %q", spec.Sort)
	}
	if spec.Limit < 0 || spec.Limit > 10000 {
		return "", fmt.Errorf("limit must be between 0 and 10000")
	}

	var exprs []string
	for _, r := range spec.Rules {
		val := strings.TrimSpace(r.Value)
		if r.Field == "" && val == "" {
			continue
		}
		kind, ok := allowedSmartFields[r.Field]
		if !ok {
			return "", fmt.Errorf("unsupported filter field: %q", r.Field)
		}
		if val == "" {
			return "", fmt.Errorf("missing value for filter %q", r.Field)
		}
		expr, err := encodeSmartRule(r.Field, kind, r.Op, val)
		if err != nil {
			return "", err
		}
		exprs = append(exprs, expr)
	}
	if len(exprs) == 0 {
		return "", fmt.Errorf("add at least one rule")
	}

	parts := []string{"type=10"}
	if strings.EqualFold(spec.MatchMode, "any") && len(exprs) > 1 {
		parts = append(parts, "push=1", exprs[0])
		for _, e := range exprs[1:] {
			parts = append(parts, "or=1", e)
		}
		parts = append(parts, "pop=1")
	} else {
		parts = append(parts, exprs...)
	}
	if spec.Sort != "" {
		parts = append(parts, "sort="+url.QueryEscape(spec.Sort))
	}
	if spec.Limit > 0 {
		parts = append(parts, "limit="+strconv.Itoa(spec.Limit))
	}
	return "/library/sections/" + url.PathEscape(libraryID) + "/all?" + strings.Join(parts, "&"), nil
}

func encodeSmartRule(field, kind, op, val string) (string, error) {
	switch kind {
	case "rating":
		// Plex stores 1–5 star ratings as 2–10. Accept either 1–5 stars (e.g.
		// "4" or "4.5") or 0 (unrated).
		f, err := strconv.ParseFloat(val, 64)
		if err != nil || f < 0 || f > 10 {
			return "", fmt.Errorf("rating must be between 0 and 5 stars")
		}
		if f <= 5 {
			f *= 2
		}
		val = strconv.Itoa(int(f + 0.5))
		plexOp, err := numericPlexOp(op)
		if err != nil {
			return "", err
		}
		return field + plexOp + url.QueryEscape(val), nil

	case "int":
		if _, err := strconv.Atoi(val); err != nil {
			return "", fmt.Errorf("%s requires a whole number", field)
		}
		plexOp, err := numericPlexOp(op)
		if err != nil {
			return "", err
		}
		return field + plexOp + url.QueryEscape(val), nil

	case "date":
		// Accept relative durations like "30d", "6m", "1y" (normalized to "-30d").
		lower := strings.ToLower(val)
		if !relativeDateRe.MatchString(lower) {
			return "", fmt.Errorf("%s expects a duration like 7d, 30d, 6m, or 1y", field)
		}
		if !strings.HasPrefix(lower, "-") {
			lower = "-" + lower
		}
		switch op {
		case "", "in_last", "gt", "gte":
			return field + ">>=" + url.QueryEscape(lower), nil
		case "not_in_last", "lt", "lte":
			return field + "<<=" + url.QueryEscape(lower), nil
		default:
			return "", fmt.Errorf("unsupported date operator: %q", op)
		}

	case "tag":
		switch op {
		case "", "is", "contains":
			return field + "=" + url.QueryEscape(val), nil
		case "is_not":
			return field + "!=" + url.QueryEscape(val), nil
		default:
			return "", fmt.Errorf("unsupported operator %q for %s", op, field)
		}

	default: // string
		switch op {
		case "", "contains":
			return field + "=" + url.QueryEscape(val), nil
		case "is":
			return field + "==" + url.QueryEscape(val), nil
		case "is_not":
			return field + "!=" + url.QueryEscape(val), nil
		case "begins":
			return field + "<=" + url.QueryEscape(val), nil
		case "ends":
			return field + ">=" + url.QueryEscape(val), nil
		default:
			return "", fmt.Errorf("unsupported operator %q for %s", op, field)
		}
	}
}

func numericPlexOp(op string) (string, error) {
	switch op {
	case "", "is", "contains":
		return "=", nil
	case "is_not":
		return "!=", nil
	case "gte":
		return ">=", nil
	case "lte":
		return "<=", nil
	case "gt":
		return ">>=", nil
	case "lt":
		return "<<=", nil
	default:
		return "", fmt.Errorf("unsupported numeric operator: %q", op)
	}
}

// PreviewSmartPlaylist evaluates the smart playlist filter against Plex and
// returns the total matching track count plus up to 10 sample tracks.
func (c *Client) PreviewSmartPlaylist(libraryID string, spec SmartPlaylistSpec) (int, []Track, error) {
	path, err := BuildSmartPlaylistPath(libraryID, spec)
	if err != nil {
		return 0, nil, err
	}
	mc, err := c.getWithHeaders(path, map[string]string{
		"X-Plex-Container-Start": "0",
		"X-Plex-Container-Size":  "10",
	})
	if err != nil {
		return 0, nil, err
	}
	tracks, err := DecodeTracks(mc.MediaContainer.Metadata)
	if err != nil {
		return 0, nil, err
	}
	total := mc.MediaContainer.TotalSize
	if total == 0 {
		total = len(tracks)
	}
	if spec.Limit > 0 && total > spec.Limit {
		total = spec.Limit
	}
	return total, tracks, nil
}

// CreateSmartPlaylist creates a native Plex smart audio playlist (smart=1)
// whose membership updates live inside Plex and Plexamp.
func (c *Client) CreateSmartPlaylist(libraryID, machineID string, spec SmartPlaylistSpec) (*Playlist, error) {
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		return nil, fmt.Errorf("playlist title is required")
	}
	path, err := BuildSmartPlaylistPath(libraryID, spec)
	if err != nil {
		return nil, err
	}
	smartURI := fmt.Sprintf("server://%s/com.plexapp.plugins.library%s", machineID, path)
	p := fmt.Sprintf("/playlists?type=audio&title=%s&smart=1&uri=%s", url.QueryEscape(title), url.QueryEscape(smartURI))
	mc, _, err := c.mutate(http.MethodPost, p)
	if err != nil {
		return nil, err
	}
	playlists, err := decodePlaylists(mc.MediaContainer.Metadata)
	if err != nil || len(playlists) == 0 {
		return nil, fmt.Errorf("failed to create smart playlist - no playlist returned")
	}
	return &playlists[0], nil
}
