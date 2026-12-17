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
