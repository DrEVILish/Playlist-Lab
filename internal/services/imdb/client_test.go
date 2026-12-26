package imdb

import "testing"

func TestExtractListID(t *testing.T) {
	cases := map[string]string{
		"ls000873904":                                   "ls000873904",
		" ls000873904 ":                                 "ls000873904",
		"https://www.imdb.com/list/ls000873904/":        "ls000873904",
		"https://www.imdb.com/list/ls000873904":         "ls000873904",
		"www.imdb.com/list/ls000873904/?ref_=something": "ls000873904",
		"not-a-list":                                    "",
	}
	for in, want := range cases {
		if got := extractListID(in); got != want {
			t.Errorf("extractListID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseItemList(t *testing.T) {
	items, err := parseItemList("IMDb list ls1", `{"itemListElement":[{"item":{"url":"https://www.imdb.com/title/tt0111161/","name":"The Shawshank Redemption"}},{"item":{"url":"https://www.imdb.com/name/nm0000001/","name":"Not a title"}}]}`)
	if err != nil {
		t.Fatalf("parseItemList valid: %v", err)
	}
	if len(items) != 1 || items[0].GuidKey != "imdb://tt0111161" || items[0].Title != "The Shawshank Redemption" {
		t.Fatalf("items = %+v, want 1 movie", items)
	}

	// Non-ItemList JSON-LD (e.g. private/deleted page site metadata) must error, not return empty success.
	if _, err := parseItemList("IMDb list ls2", `{"@type":"WebSite","name":"IMDb"}`); err == nil {
		t.Fatal("expected error for JSON-LD without itemListElement")
	}
}
