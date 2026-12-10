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

func TestParseCSV_UTF8BOMAndPartialHeaderFallback(t *testing.T) {
	// UTF-8 BOM before "Artist,Title" must not break header detection or duplicate Title into Artist.
	bomCSV := "\xef\xbb\xbfArtist,Title\nQueen,Bohemian Rhapsody\n"
	res, err := Parse(bomCSV, "bom.csv")
	if err != nil {
		t.Fatalf("Parse BOM CSV: %v", err)
	}
	if len(res.Tracks) != 1 || res.Tracks[0].Artist != "Queen" || res.Tracks[0].Title != "Bohemian Rhapsody" {
		t.Fatalf("BOM CSV tracks = %+v, want Queen / Bohemian Rhapsody", res.Tracks)
	}

	// Unrecognized artist column name with Title in column 1 must fall back to column 0, not column 1.
	partialCSV := "Performer,Title\nDaft Punk,One More Time\n"
	res, err = Parse(partialCSV, "partial.csv")
	if err != nil {
		t.Fatalf("Parse partial-header CSV: %v", err)
	}
	if len(res.Tracks) != 1 || res.Tracks[0].Artist != "Daft Punk" || res.Tracks[0].Title != "One More Time" {
		t.Fatalf("partial-header CSV tracks = %+v, want Daft Punk / One More Time", res.Tracks)
	}
}

func TestParse_PlainTxtAndXSPFAttributesCDATA(t *testing.T) {
	res, err := Parse("Radiohead - Karma Police\nPortishead - Glory Box\n", "favorites.txt")
	if err != nil {
		t.Fatalf("Parse plain .txt: %v", err)
	}
	if len(res.Tracks) != 2 || res.Tracks[0].Artist != "Radiohead" || res.Tracks[0].Title != "Karma Police" {
		t.Fatalf("plain .txt tracks = %+v", res.Tracks)
	}

	xspf := `<?xml version="1.0" encoding="UTF-8"?>
<playlist version="1" xmlns="http://xspf.org/ns/0/">
  <title><![CDATA[My <Cool> List]]></title>
  <trackList>
    <track xml:lang="en">
      <title><![CDATA[Paranoid Android]]></title>
      <creator>Radiohead</creator>
      <album>OK Computer</album>
    </track>
  </trackList>
</playlist>`
	res, err = Parse(xspf, "list.xspf")
	if err != nil {
		t.Fatalf("Parse XSPF: %v", err)
	}
	if res.Name != "My <Cool> List" || len(res.Tracks) != 1 || res.Tracks[0].Title != "Paranoid Android" || res.Tracks[0].Artist != "Radiohead" {
		t.Fatalf("XSPF result = %+v", res)
	}
}
