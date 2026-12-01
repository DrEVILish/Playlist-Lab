package fileimport

import (
	"strings"
	"testing"
)

func TestParseXSPFFallbackTitleAndNumericEntities(t *testing.T) {
	xspf := `<playlist><trackList><track><title>Don&#39;t Stop Me Now</title><creator>Queen</creator></track></trackList></playlist>`
	res, err := Parse(xspf, "my-favorites.xspf")
	if err != nil {
		t.Fatalf("Parse XSPF: %v", err)
	}
	if res.Name != "my-favorites" {
		t.Fatalf("Name = %q, want %q", res.Name, "my-favorites")
	}
	if len(res.Tracks) != 1 || res.Tracks[0].Title != "Don't Stop Me Now" {
		t.Fatalf("Tracks = %+v, want unescaped apostrophe", res.Tracks)
	}
}

func TestParsePLSLongLineDoesNotTruncate(t *testing.T) {
	longComment := "File1=http://example.com/" + strings.Repeat("a", 70*1024)
	pls := "[playlist]\n" + longComment + "\nTitle1=Queen - Bohemian Rhapsody\n"
	res, err := Parse(pls, "long.pls")
	if err != nil {
		t.Fatalf("Parse PLS: %v", err)
	}
	if len(res.Tracks) != 1 || res.Tracks[0].Title != "Bohemian Rhapsody" || res.Tracks[0].Artist != "Queen" {
		t.Fatalf("Tracks = %+v", res.Tracks)
	}
}
