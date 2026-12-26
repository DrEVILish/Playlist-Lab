package plex

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildSmartPlaylistPathAllAndAny(t *testing.T) {
	allPath, err := BuildSmartPlaylistPath("4", SmartPlaylistSpec{
		MatchMode: "all",
		Sort:      "random",
		Limit:     50,
		Rules: []SmartRule{
			{Field: "track.userRating", Op: "gte", Value: "4"},
			{Field: "track.lastViewedAt", Op: "not_in_last", Value: "30d"},
			{Field: "artist.genre", Op: "is", Value: "Indie Rock"},
		},
	})
	if err != nil {
		t.Fatalf("BuildSmartPlaylistPath(all): %v", err)
	}
	wantParts := []string{
		"/library/sections/4/all?type=10",
		"track.userRating>=8",
		"track.lastViewedAt<<=-30d",
		"artist.genre=Indie+Rock",
		"sort=random",
		"limit=50",
	}
	for _, want := range wantParts {
		if !strings.Contains(allPath, want) {
			t.Errorf("allPath = %q, missing %q", allPath, want)
		}
	}

	anyPath, err := BuildSmartPlaylistPath("4", SmartPlaylistSpec{
		MatchMode: "any",
		Rules: []SmartRule{
			{Field: "track.mood", Op: "is", Value: "Chill"},
			{Field: "album.year", Op: "gte", Value: "2020"},
		},
	})
	if err != nil {
		t.Fatalf("BuildSmartPlaylistPath(any): %v", err)
	}
	if !strings.Contains(anyPath, "push=1&track.mood=Chill&or=1&album.year>=2020&pop=1") {
		t.Errorf("anyPath = %q, want push/or/pop group", anyPath)
	}
}

func TestBuildSmartPlaylistPathValidation(t *testing.T) {
	if _, err := BuildSmartPlaylistPath("4", SmartPlaylistSpec{}); err == nil {
		t.Fatal("expected error with 0 rules")
	}
	if _, err := BuildSmartPlaylistPath("4", SmartPlaylistSpec{
		Rules: []SmartRule{{Field: "evil.field", Op: "is", Value: "x"}},
	}); err == nil {
		t.Fatal("expected error for unsupported field")
	}
	if _, err := BuildSmartPlaylistPath("4", SmartPlaylistSpec{
		Rules: []SmartRule{{Field: "track.lastViewedAt", Op: "in_last", Value: "yesterday"}},
	}); err == nil {
		t.Fatal("expected error for invalid relative date")
	}
}

func TestCreateSmartPlaylistPostsSmart1(t *testing.T) {
	var gotMethod, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"smart-77","title":"4+ Unheard","smart":true}]}}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	pl, err := c.CreateSmartPlaylist("3", "machine-xyz", SmartPlaylistSpec{
		Title: "4+ Unheard",
		Sort:  "random",
		Limit: 25,
		Rules: []SmartRule{{Field: "track.viewCount", Op: "is", Value: "0"}},
	})
	if err != nil {
		t.Fatalf("CreateSmartPlaylist: %v", err)
	}
	if pl.RatingKey != "smart-77" || !pl.Smart {
		t.Fatalf("playlist = %+v, want smart-77 with Smart=true", pl)
	}
	if gotMethod != http.MethodPost || !strings.Contains(gotQuery, "smart=1") || !strings.Contains(gotQuery, "machine-xyz") {
		t.Fatalf("request = %s ?%s, want POST with smart=1 and machine-xyz", gotMethod, gotQuery)
	}
}

func TestBuildSmartPlaylistPathNestedRuleGroups(t *testing.T) {
	// (artist.genre = Rock OR artist.genre = Indie) AND track.userRating >= 4 stars AND (album.year >= 2010 AND track.viewCount = 0)
	got, err := BuildSmartPlaylistPath("4", SmartPlaylistSpec{
		Sort:  "random",
		Limit: 100,
		Root: &SmartRuleGroup{
			MatchMode: "all",
			Rules: []SmartRule{
				{Field: "track.userRating", Op: "gte", Value: "4"},
			},
			Groups: []SmartRuleGroup{
				{
					MatchMode: "any",
					Rules: []SmartRule{
						{Field: "artist.genre", Op: "is", Value: "Rock"},
						{Field: "artist.genre", Op: "is", Value: "Indie"},
					},
				},
				{
					MatchMode: "all",
					Rules: []SmartRule{
						{Field: "album.year", Op: "gte", Value: "2010"},
						{Field: "track.viewCount", Op: "is", Value: "0"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildSmartPlaylistPath(nested): %v", err)
	}
	want := "/library/sections/4/all?type=10&track.userRating>=8&push=1&artist.genre=Rock&or=1&artist.genre=Indie&pop=1&push=1&album.year>=2010&and=1&track.viewCount=0&pop=1&sort=random&limit=100"
	if got != want {
		t.Fatalf("nested path =\n  %s\nwant:\n  %s", got, want)
	}
}

func TestParseSmartPlaylistContentRoundTrip(t *testing.T) {
	original := SmartPlaylistSpec{
		Sort:  "random",
		Limit: 75,
		Root: &SmartRuleGroup{
			MatchMode: "all",
			Rules: []SmartRule{
				{Field: "track.userRating", Op: "gte", Value: "4"},
				{Field: "track.lastViewedAt", Op: "not_in_last", Value: "30d"},
			},
			Groups: []SmartRuleGroup{
				{
					MatchMode: "any",
					Rules: []SmartRule{
						{Field: "artist.genre", Op: "is", Value: "Rock"},
						{Field: "artist.genre", Op: "is", Value: "Indie"},
					},
				},
			},
		},
	}
	path, err := BuildSmartPlaylistPath("4", original)
	if err != nil {
		t.Fatalf("BuildSmartPlaylistPath: %v", err)
	}
	parsed, err := ParseSmartPlaylistContent(path)
	if err != nil {
		t.Fatalf("ParseSmartPlaylistContent: %v", err)
	}
	if parsed.Sort != "random" || parsed.Limit != 75 {
		t.Fatalf("sort=%q limit=%d, want random / 75", parsed.Sort, parsed.Limit)
	}
	if len(parsed.Root.Rules) != 2 || parsed.Root.Rules[0].Value != "4" || parsed.Root.Rules[1].Value != "30d" {
		t.Fatalf("root rules = %+v", parsed.Root.Rules)
	}
	if len(parsed.Root.Groups) != 1 || parsed.Root.Groups[0].MatchMode != "any" || len(parsed.Root.Groups[0].Rules) != 2 {
		t.Fatalf("root groups = %+v", parsed.Root.Groups)
	}

	// Low ratings (0.5–2.5 stars = Plex 1–5) and unsorted playlists must round-trip without doubling or forcing random sort.
	lowParsed, err := ParseSmartPlaylistContent("/library/sections/4/all?type=10&track.userRating>=4&and=1&track.userRating<=5")
	if err != nil {
		t.Fatalf("ParseSmartPlaylistContent(low rating): %v", err)
	}
	if lowParsed.Sort != "" {
		t.Fatalf("unsorted Sort = %q, want empty", lowParsed.Sort)
	}
	if len(lowParsed.Root.Rules) != 2 || lowParsed.Root.Rules[0].Value != "2" || lowParsed.Root.Rules[1].Value != "2.5" {
		t.Fatalf("low rating rules = %+v, want values 2 and 2.5", lowParsed.Root.Rules)
	}
}

func TestRankFuzzySuggestionsDiacriticsPunctuationAndTypos(t *testing.T) {
	pool := []string{
		"Björk", "Sigur Rós", "Radiohead", "AC/DC", "Motörhead", "Pink Floyd", "P!nk",
		"LP", "L7", "Lauv", "Lorde", "Lizzo", "LANY", "Lana Del Rey", "Linkin Park",
		"L'Orchestra Cinématique", "L’Impératrice",
	}

	cases := []struct {
		query string
		want  string
	}{
		{"bjork", "Björk"},
		{"sigur ros", "Sigur Rós"},
		{"acdc", "AC/DC"},
		{"radohead", "Radiohead"},
		{"motorhed", "Motörhead"},
		{"floyd", "Pink Floyd"},
		{"pnk", "P!nk"},
		{"L'", "L’Impératrice"}, // both L' artists beat LP/L7/Lorde; shorter L' artist wins tie
		{"L'orch", "L'Orchestra Cinématique"},
		{"orchestra cinema", "L'Orchestra Cinématique"},
		{"orchesta cinema", "L'Orchestra Cinématique"},
		{"l cinema", "L'Orchestra Cinématique"},
	}
	for _, tc := range cases {
		got := rankFuzzySuggestions(pool, tc.query, 5)
		if len(got) == 0 || got[0] != tc.want {
			t.Errorf("rankFuzzySuggestions(%q) = %v, want top match %q", tc.query, got, tc.want)
		}
	}
	// Both L' artists (ASCII and curly apostrophe) must rank above plain L* artists.
	lApostrophe := rankFuzzySuggestions(pool, "L'", 5)
	if len(lApostrophe) < 2 || lApostrophe[0] != "L’Impératrice" || lApostrophe[1] != "L'Orchestra Cinématique" {
		t.Errorf("rankFuzzySuggestions(\"L'\") = %v, want both L' artists at top", lApostrophe)
	}
	pinkMatches := rankFuzzySuggestions(pool, "pink", 5)
	if len(pinkMatches) < 2 || pinkMatches[0] != "Pink Floyd" || pinkMatches[1] != "P!nk" {
		t.Errorf("rankFuzzySuggestions(\"pink\") = %v, want [Pink Floyd P!nk]", pinkMatches)
	}
}

func TestSmartPlaylistMonthsAreNotMinutes(t *testing.T) {
	path, err := BuildSmartPlaylistPath("4", SmartPlaylistSpec{
		Rules: []SmartRule{{Field: "track.addedAt", Op: "in_last", Value: "6mon"}},
	})
	if err != nil || !strings.HasSuffix(path, "track.addedAt>>=-6mon") {
		t.Fatalf("path = %q, err = %v, want Plex's month unit", path, err)
	}
	spec, err := ParseSmartPlaylistContent(path)
	if err != nil || spec.Root.Rules[0] != (SmartRule{Field: "track.addedAt", Op: "in_last", Value: "6mon"}) {
		t.Fatalf("parsed = %+v, err = %v", spec.Root, err)
	}
}

// Content written by Plex itself must survive being opened and saved again.
func TestParseSmartPlaylistContentKeepsPlexWrittenRules(t *testing.T) {
	cases := map[string]string{
		"escaped operator":  "/library/sections/4/all?type=10&track.addedAt%3E%3E=-6mon&artist.genre=Rock",
		"escaped not-equal": "/library/sections/4/all?type=10&artist.genre%21=Rock",
		"exact title":       "/library/sections/4/all?type=10&track.title%3D=Creep",
		"value with equals": "/library/sections/4/all?type=10&track.title=%3DX%3E",
		"wrapped path":      "%2Flibrary%2Fsections%2F4%2Fall%3Ftype%3D10%26artist.genre%3DR%2526B",
		"unlisted sort":     "/library/sections/4/all?type=10&artist.genre=Rock&sort=artist.titleSort%2Calbum.year%3Adesc",
		"half-star rating":  "/library/sections/4/all?type=10&track.userRating>=7&track.userRating!=2",
		"minutes and secs":  "/library/sections/4/all?type=10&track.addedAt>>=-15m&track.lastViewedAt<<=-30s",
	}
	want := map[string]string{
		"escaped operator":  "track.addedAt>>=-6mon&artist.genre=Rock",
		"escaped not-equal": "artist.genre!=Rock",
		"exact title":       "track.title==Creep",
		"value with equals": "track.title=%3DX%3E",
		"wrapped path":      "artist.genre=R%26B",
		"unlisted sort":     "artist.genre=Rock&sort=artist.titleSort%2Calbum.year%3Adesc",
		"half-star rating":  "track.userRating>=7&track.userRating!=2",
		"minutes and secs":  "track.addedAt>>=-15m&track.lastViewedAt<<=-30s",
	}
	for name, content := range cases {
		spec, err := ParseSmartPlaylistContent(content)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got, err := BuildSmartPlaylistPath("4", spec)
		if err != nil || got != "/library/sections/4/all?type=10&"+want[name] {
			t.Errorf("%s: saved as %q (%v), want %q", name, got, err, want[name])
		}
	}
}

func TestParseSmartPlaylistContentReportsWhatItWouldLose(t *testing.T) {
	for _, query := range []string{
		"type=10&artist.genre=Rock&album.studio=ECM",
		"type=10&push=1&artist.genre=Rock&or=1&album.studio=ECM&pop=1",
		"type=10&track.title!==Creep",
		"type=10&track.addedAt>>=2024-01-01",
		"type=10&push=1&artist.genre=A&or=1&artist.genre=B&and=1&artist.genre=C&pop=1",
		"type=9&artist.genre=Rock",
		"type=10&track.userRating>=12",
		"type=10&track.viewCount=1.5",
		"type=10&artist.genre=Rock&limit=20000",
	} {
		if _, err := ParseSmartPlaylistContent("/library/sections/4/all?" + query); err == nil {
			t.Errorf("%s: want an error, saving this would change the playlist", query)
		}
	}
	if _, err := ParseSmartPlaylistContent(""); err == nil {
		t.Error("missing content must not look like a playlist without rules")
	}
}

func TestUpdateSmartPlaylistFailureLeavesPlaylistAlone(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		http.Error(w, "busy", http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, "tok", "cid", "Playlist Lab").UpdateSmartPlaylist("9", "4", "machine", SmartPlaylistSpec{
		Title: "Rock", Rules: []SmartRule{{Field: "artist.genre", Op: "is", Value: "Rock"}},
	})
	if err == nil || strings.Join(methods, ",") != "PUT" {
		t.Fatalf("err = %v, requests = %v, want an error after a single PUT", err, methods)
	}
}

func TestUpdateSmartPlaylistSuccessAndRenameFailure(t *testing.T) {
	failRename := false
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/playlists/9" && failRename {
			http.Error(w, "rename failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	spec := SmartPlaylistSpec{Title: "New Name", Rules: []SmartRule{{Field: "artist.genre", Op: "is", Value: "Rock"}}}

	pl, err := c.UpdateSmartPlaylist("9", "4", "machine", spec)
	if err != nil || pl.RatingKey != "9" || pl.Title != "New Name" {
		t.Fatalf("UpdateSmartPlaylist = (%+v, %v)", pl, err)
	}
	if strings.Join(paths, ",") != "PUT /playlists/9/items,PUT /playlists/9" {
		t.Fatalf("requests = %v", paths)
	}

	failRename = true
	if _, err := c.UpdateSmartPlaylist("9", "4", "machine", spec); err == nil || !strings.Contains(err.Error(), "new name") {
		t.Fatalf("expected rename error, got %v", err)
	}
}

func TestSuggestSmartValuesAllFieldKindsAndFallback(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RequestURI())
		switch {
		case r.URL.Path == "/library/sections/1/genre":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"title":"Post-Rock"},{"title":"Ambient"}]}}`))
		case r.URL.Query().Get("track.title") != "":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"title":"Paranoid Android"},{"title":"Paranoid Android"},{"title":"Paranoia"}]}}`))
		case r.URL.Query().Get("artist.title") != "":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"title":"Newcomer Band"}]}}`))
		case r.URL.Query().Get("type") == "8":
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":2,"Metadata":[{"title":"Radiohead"},{"title":"Björk"}]}}`))
		case r.URL.Query().Get("type") == "9":
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[{"title":"OK Computer"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "cid", "Playlist Lab")

	if got, err := c.SuggestSmartValues("1", "track.title", "paranoid", 10); err != nil || len(got) != 2 || got[0] != "Paranoid Android" {
		t.Fatalf("track.title suggest = %v, %v", got, err)
	}
	if got, err := c.SuggestSmartValues("1", "artist.title", "bjork", 10); err != nil || len(got) != 1 || got[0] != "Björk" {
		t.Fatalf("artist.title suggest = %v, %v", got, err)
	}
	// Cache miss fallback queries Plex directly via searchSectionTitlesFallback -> searchTitles.
	if got, err := c.SuggestSmartValues("1", "artist.title", "newcomer", 10); err != nil || len(got) != 1 || got[0] != "Newcomer Band" {
		t.Fatalf("artist.title fallback = %v, %v", got, err)
	}
	if got, err := c.SuggestSmartValues("1", "album.title", "computer", 10); err != nil || len(got) != 1 || got[0] != "OK Computer" {
		t.Fatalf("album.title suggest = %v, %v", got, err)
	}
	if got, err := c.SuggestSmartValues("1", "artist.genre", "rock", 10); err != nil || len(got) != 1 || got[0] != "Post-Rock" {
		t.Fatalf("artist.genre suggest = %v, %v", got, err)
	}
	if got, err := c.SuggestSmartValues("1", "track.audioCodec", "fla", 10); err != nil || len(got) == 0 || got[0] != "flac" {
		t.Fatalf("track.audioCodec suggest = %v, %v", got, err)
	}
}

func TestCachedSectionTitles_DoesNotCachePartialPages(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"MediaContainer":{"totalSize":2501,"Metadata":[`)
	for i := 0; i < 2500; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"title":"Artist `)
		b.WriteString(strings.Repeat("a", 1))
		b.WriteString(`"}`)
	}
	b.WriteString(`]}}`)
	page1 := b.String()

	failPage2 := true
	page2Hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Container-Start") == "2500" {
			page2Hits++
			if failPage2 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":2501,"Metadata":[{"title":"Zebra Page Two"}]}}`))
			return
		}
		_, _ = w.Write([]byte(page1))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	items1, err := c.cachedSectionTitles("9", "8")
	if err != nil {
		t.Fatalf("first call unexpected error: %v", err)
	}
	if len(items1) != 1 {
		t.Fatalf("first call len = %d, want 1", len(items1))
	}

	// Second call must re-fetch (not serve the truncated page-1 result from cache) and pick up page 2.
	failPage2 = false
	items2, err := c.cachedSectionTitles("9", "8")
	if err != nil {
		t.Fatalf("second call unexpected error: %v", err)
	}
	if page2Hits != 2 || len(items2) != 2 {
		t.Fatalf("page2Hits=%d len=%d, want 2 and 2 (partial page must not be cached)", page2Hits, len(items2))
	}
}

func TestCachedSectionTitles_ShortPagesContinueAndCoalesce(t *testing.T) {
	var page0Hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Plex-Container-Start") {
		case "0":
			page0Hits++
			// Server caps page size at 2 even though client asked for 2500.
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":3,"Metadata":[{"title":"Alpha"},{"title":"Beta"}]}}`))
		case "2":
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":3,"Metadata":[{"title":"Gamma"}]}}`))
		default:
			t.Errorf("unexpected container start %q", r.Header.Get("X-Plex-Container-Start"))
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "tok", "cid", "Playlist Lab")
	items, err := c.cachedSectionTitles("7", "8")
	if err != nil {
		t.Fatalf("cachedSectionTitles: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3 across short pages", len(items))
	}
	if page0Hits != 1 {
		t.Fatalf("page0Hits = %d, want 1", page0Hits)
	}
}
