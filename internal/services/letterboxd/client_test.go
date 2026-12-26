package letterboxd

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/services/browser"
)

func TestExtractListPath(t *testing.T) {
	cases := map[string]string{
		"https://letterboxd.com/alexanderh/list/letterboxd-one-million-watched-club/":        "alexanderh/list/letterboxd-one-million-watched-club",
		"https://letterboxd.com/alexanderh/list/letterboxd-one-million-watched-club/page/2/": "alexanderh/list/letterboxd-one-million-watched-club",
		"https://letterboxd.com/alexanderh/list/letterboxd-one-million-watched-club/detail/": "alexanderh/list/letterboxd-one-million-watched-club",
		"letterboxd.com/alexanderh/list/letterboxd-one-million-watched-club":                 "alexanderh/list/letterboxd-one-million-watched-club",
		"alexanderh/list/letterboxd-one-million-watched-club/":                        "alexanderh/list/letterboxd-one-million-watched-club",
		"not-a-list-url": "",
	}
	for in, want := range cases {
		if got := extractListPath(in); got != want {
			t.Errorf("extractListPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseFilmSlugs(t *testing.T) {
	in := `["/film/inception/","/film/fight-club/","/film/inception/"]`
	got := parseFilmSlugs(in)
	want := []string{"inception", "fight-club", "inception"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseFilmSlugs(%q) = %v, want %v", in, got, want)
	}
}

// A list or film page that can't be read must fail the list: the collection
// sync removes every film missing from the result.
func TestGetListItemsFailsOnPartialRead(t *testing.T) {
	prev := browserScrape
	defer func() { browserScrape = prev }()
	calls := 0
	browserScrape = func(_ context.Context, _ string, _ time.Duration, pageURL string, _ []string, _ func(context.Context, *browser.Page) error) error {
		calls++
		return errors.New("timeout")
	}
	if items, err := GetListItems(context.Background(), "me/list/best", 5); err == nil {
		t.Fatalf("got %v, want an error", items)
	}
	if calls != 2 {
		t.Fatalf("page tried %d times, want one retry", calls)
	}
}
