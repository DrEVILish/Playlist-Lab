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
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

// SmartRuleGroup is a recursive boolean group (matching Plex Web / Plexamp's
// "Match all/any of the following" groups with nested rule groups).
type SmartRuleGroup struct {
	MatchMode string           `json:"matchMode"` // "all" (AND) or "any" (OR)
	Rules     []SmartRule      `json:"rules,omitempty"`
	Groups    []SmartRuleGroup `json:"groups,omitempty"`
}

// SmartPlaylistSpec defines a native Plex audio smart playlist (smart=1),
// matching the custom filter & rule-group builder in Plex Web and Plexamp.
// Callers may supply either the recursive Root group or flat MatchMode+Rules
// (legacy/simple callers).
type SmartPlaylistSpec struct {
	Title     string          `json:"title"`
	MatchMode string          `json:"matchMode,omitempty"` // "all" (AND) or "any" (OR)
	Sort      string          `json:"sort"`                // Plex sort key (e.g. "random", "addedAt:desc")
	Limit     int             `json:"limit"`               // 0 = unlimited
	Rules     []SmartRule     `json:"rules,omitempty"`
	Root      *SmartRuleGroup `json:"root,omitempty"`
}

const maxSmartGroupDepth = 6

var allowedSmartFields = map[string]string{
	"track.title":        "string",
	"artist.title":       "string",
	"album.title":        "string",
	"artist.genre":       "tag",
	"album.genre":        "tag",
	"track.mood":         "tag",
	"album.mood":         "tag",
	"album.year":         "int",
	"track.userRating":   "rating",
	"track.viewCount":    "int",
	"track.skipCount":    "int",
	"track.lastViewedAt": "date",
	"track.addedAt":      "date",
	"track.audioCodec":   "tag",
	"artist.country":     "tag",
	"album.collection":   "tag",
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
// relative Plex path for a smart audio playlist, compiling nested rule groups
// using Plex's push=1 / and=1 / or=1 / pop=1 stack grammar.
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

	root := spec.Root
	if root == nil {
		root = &SmartRuleGroup{
			MatchMode: spec.MatchMode,
			Rules:     spec.Rules,
		}
	}

	exprs, err := encodeSmartGroup(*root, 0, true)
	if err != nil {
		return "", err
	}
	if len(exprs) == 0 {
		return "", fmt.Errorf("add at least one rule")
	}

	parts := append([]string{"type=10"}, exprs...)
	if spec.Sort != "" {
		parts = append(parts, "sort="+url.QueryEscape(spec.Sort))
	}
	if spec.Limit > 0 {
		parts = append(parts, "limit="+strconv.Itoa(spec.Limit))
	}
	return "/library/sections/" + url.PathEscape(libraryID) + "/all?" + strings.Join(parts, "&"), nil
}

func encodeSmartGroup(g SmartRuleGroup, depth int, isRoot bool) ([]string, error) {
	if depth > maxSmartGroupDepth {
		return nil, fmt.Errorf("rule groups cannot be nested more than %d levels deep", maxSmartGroupDepth)
	}
	var children [][]string
	for _, r := range g.Rules {
		val := strings.TrimSpace(r.Value)
		if r.Field == "" && val == "" {
			continue
		}
		kind, ok := allowedSmartFields[r.Field]
		if !ok {
			return nil, fmt.Errorf("unsupported filter field: %q", r.Field)
		}
		if val == "" {
			return nil, fmt.Errorf("missing value for filter %q", r.Field)
		}
		expr, err := encodeSmartRule(r.Field, kind, r.Op, val)
		if err != nil {
			return nil, err
		}
		children = append(children, []string{expr})
	}
	for _, sub := range g.Groups {
		subTokens, err := encodeSmartGroup(sub, depth+1, false)
		if err != nil {
			return nil, err
		}
		if len(subTokens) > 0 {
			children = append(children, subTokens)
		}
	}
	if len(children) == 0 {
		return nil, nil
	}
	if len(children) == 1 {
		return children[0], nil
	}

	isAny := strings.EqualFold(g.MatchMode, "any")
	var out []string
	// Wrap in push=1 ... pop=1 whenever this is a nested group or an OR group.
	wrap := !isRoot || isAny
	if wrap {
		out = append(out, "push=1")
	}
	for i, child := range children {
		if i > 0 {
			if isAny {
				out = append(out, "or=1")
			} else if !isRoot {
				out = append(out, "and=1")
			}
		}
		out = append(out, child...)
	}
	if wrap {
		out = append(out, "pop=1")
	}
	return out, nil
}

func encodeSmartRule(field, kind, op, val string) (string, error) {
	switch kind {
	case "rating":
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
// returns the total matching track count plus up to 25 sample tracks.
func (c *Client) PreviewSmartPlaylist(libraryID string, spec SmartPlaylistSpec) (int, []Track, error) {
	path, err := BuildSmartPlaylistPath(libraryID, spec)
	if err != nil {
		return 0, nil, err
	}
	mc, err := c.getWithHeaders(path, map[string]string{
		"X-Plex-Container-Start": "0",
		"X-Plex-Container-Size":  "25",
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

// UpdateSmartPlaylist updates an existing native Plex smart playlist's filter
// rules and title. It tries Plex's in-place PUT /playlists/{id}/items?uri=...
// first (preserving the playlist's ratingKey), and falls back to safely
// creating the replacement before deleting the old playlist if the server
// rejects in-place smart-URI updates.
func (c *Client) UpdateSmartPlaylist(playlistID, libraryID, machineID string, spec SmartPlaylistSpec) (*Playlist, error) {
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		return nil, fmt.Errorf("playlist title is required")
	}
	path, err := BuildSmartPlaylistPath(libraryID, spec)
	if err != nil {
		return nil, err
	}
	smartURI := fmt.Sprintf("server://%s/com.plexapp.plugins.library%s", machineID, path)
	putPath := "/playlists/" + url.PathEscape(playlistID) + "/items?uri=" + url.QueryEscape(smartURI)
	if _, _, err := c.mutate(http.MethodPut, putPath); err == nil {
		_ = c.RenamePlaylist(playlistID, title)
		if updated, gerr := c.GetPlaylist(playlistID); gerr == nil && updated != nil {
			return updated, nil
		}
		return &Playlist{RatingKey: playlistID, Title: title, Smart: true}, nil
	}
	// Fallback: create replacement first, then delete the old smart playlist.
	created, err := c.CreateSmartPlaylist(libraryID, machineID, spec)
	if err != nil {
		return nil, err
	}
	if created.RatingKey != playlistID {
		_ = c.DeletePlaylist(playlistID)
	}
	return created, nil
}

// ParseSmartPlaylistContent parses a Plex smart playlist's content URI
// (e.g. "/library/sections/4/all?type=10&push=1&artist.genre=Rock&or=1&artist.genre=Indie&pop=1&sort=random&limit=50")
// back into a SmartPlaylistSpec with nested SmartRuleGroups so existing smart
// playlists (from Playlist Lab, Plex Web, or Plexamp) can be edited in place.
func ParseSmartPlaylistContent(content string) (SmartPlaylistSpec, error) {
	spec := SmartPlaylistSpec{
		Sort: "random",
		Root: &SmartRuleGroup{MatchMode: "all"},
	}
	idx := strings.Index(content, "?")
	if idx < 0 {
		return spec, nil
	}
	rawQuery := content[idx+1:]
	if rawQuery == "" {
		return spec, nil
	}

	stack := []*SmartRuleGroup{spec.Root}
	cur := func() *SmartRuleGroup { return stack[len(stack)-1] }

	// Plex operators ordered longest-first so >= / <= / >>= / <<= / == / != match before =.
	plexOps := []string{">>=", "<<=", "==", "!=", ">=", "<=", "="}

	for _, token := range strings.Split(rawQuery, "&") {
		if token == "" {
			continue
		}
		switch token {
		case "push=1":
			child := &SmartRuleGroup{MatchMode: "all"}
			stack = append(stack, child)
			continue
		case "pop=1":
			if len(stack) > 1 {
				popped := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				parent := cur()
				if len(popped.Rules) > 0 || len(popped.Groups) > 0 {
					parent.Groups = append(parent.Groups, *popped)
				}
			}
			continue
		case "or=1":
			cur().MatchMode = "any"
			continue
		case "and=1":
			cur().MatchMode = "all"
			continue
		}

		// Split token by the first matching Plex operator.
		var rawKey, rawOp, rawVal string
		bestIdx := -1
		for _, op := range plexOps {
			if p := strings.Index(token, op); p > 0 {
				if bestIdx == -1 || p < bestIdx || (p == bestIdx && len(op) > len(rawOp)) {
					bestIdx = p
					rawKey = token[:p]
					rawOp = op
					rawVal = token[p+len(op):]
				}
			}
		}
		if bestIdx < 0 {
			continue
		}
		key, _ := url.QueryUnescape(rawKey)
		val, _ := url.QueryUnescape(rawVal)

		switch key {
		case "type", "includeCollections", "includeExternalMedia", "includeAdvanced", "includeMeta":
			continue
		case "sort":
			if allowedSmartSorts[val] {
				spec.Sort = val
			}
			continue
		case "limit":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				spec.Limit = n
			}
			continue
		}

		kind, ok := allowedSmartFields[key]
		if !ok {
			continue
		}
		op, normVal := decodeSmartRule(kind, rawOp, val)
		cur().Rules = append(cur().Rules, SmartRule{Field: key, Op: op, Value: normVal})
	}

	// Unwind any unclosed push groups defensively.
	for len(stack) > 1 {
		popped := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if len(popped.Rules) > 0 || len(popped.Groups) > 0 {
			cur().Groups = append(cur().Groups, *popped)
		}
	}

	// If root has no direct rules and exactly 1 child group (e.g. a top-level OR
	// group wrapped in push=1...pop=1), hoist that child group as root so the
	// UI opens cleanly without a redundant wrapper box.
	if len(spec.Root.Rules) == 0 && len(spec.Root.Groups) == 1 {
		hoisted := spec.Root.Groups[0]
		spec.Root = &hoisted
	}
	return spec, nil
}

func decodeSmartRule(kind, rawOp, val string) (string, string) {
	switch kind {
	case "rating":
		if f, err := strconv.ParseFloat(val, 64); err == nil && f > 5 {
			val = strconv.FormatFloat(f/2, 'f', -1, 64)
		}
		return decodeNumericOp(rawOp), val
	case "int":
		return decodeNumericOp(rawOp), val
	case "date":
		val = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(val)), "-")
		if rawOp == "<<=" || rawOp == "<=" {
			return "not_in_last", val
		}
		return "in_last", val
	case "tag":
		if rawOp == "!=" {
			return "is_not", val
		}
		return "is", val
	default: // string
		switch rawOp {
		case "==":
			return "is", val
		case "!=":
			return "is_not", val
		case "<=":
			return "begins", val
		case ">=":
			return "ends", val
		default:
			return "contains", val
		}
	}
}

func decodeNumericOp(rawOp string) string {
	switch rawOp {
	case "!=":
		return "is_not"
	case ">=":
		return "gte"
	case "<=":
		return "lte"
	case ">>=":
		return "gt"
	case "<<=":
		return "lt"
	default:
		return "is"
	}
}
