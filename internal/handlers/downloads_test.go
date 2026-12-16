package handlers

import "testing"

func TestRankUnifiedSearchRows_BestResultsFirst(t *testing.T) {
	query := "Bohemian Rhapsody"
	rows := []unifiedSearchRow{
		{Kind: "Artist", Title: "The Rhapsody Tribute", Subtitle: "Deezer artist"},
		{Kind: "Playlist", Title: "Bohemian Rhapsody Vibes", Subtitle: "By user123"},
		{Kind: "Track", Title: "Bohemian Rhapsody", Subtitle: "Queen · A Night at the Opera"},
		{Kind: "Album", Title: "Bohemian Rhapsody (OST)", Subtitle: "Queen · album"},
	}
	for i := range rows {
		rows[i].score = scoreUnifiedSearchRow(query, rows[i], 0)
	}
	ranked := rankUnifiedSearchRows(query, rows)
	if ranked[0].Kind != "Track" || ranked[0].Title != "Bohemian Rhapsody" {
		t.Fatalf("top result = %+v, want exact Track match Bohemian Rhapsody", ranked[0])
	}
	if ranked[len(ranked)-1].Kind != "Artist" {
		t.Fatalf("weakest partial artist match should be last, got %+v", ranked[len(ranked)-1])
	}
}
