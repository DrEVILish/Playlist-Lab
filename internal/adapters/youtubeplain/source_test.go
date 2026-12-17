package youtubeplain

import "testing"

func TestSplitVideoTitle(t *testing.T) {
	cases := []struct{ title, channel, wantTitle, wantArtist string }{
		{"The La's - There She Goes", "TheLasVEVO", "There She Goes", "The La's"},
		{"Morrissey - Suedehead (Official Music Video)", "RHINO", "Suedehead", "Morrissey"},
		{"Catatonia - Road Rage (Official Music Video) [HD Remaster]", "RHINO", "Road Rage", "Catatonia"},
		{"The Icicle Works - Understanding Jane HD", "Beggars Banquet Records", "Understanding Jane", "The Icicle Works"},
		{"Sleeper – Inbetweener (Video)", "Sleeper", "Inbetweener", "Sleeper"},
		{"Stay Beautiful - Manic Street Preachers", "Manic Street Preachers", "Stay Beautiful", "Manic Street Preachers"},
		{"There She Goes", "The La's - Topic", "There She Goes", "The La's"},
		{"Wonderwall", "OasisVEVO", "Wonderwall", "Oasis"},
		{"Anti-Hero", "Taylor Swift", "Anti-Hero", "Taylor Swift"},
		{"Silence Is Easy", "Starsailor Official", "Silence Is Easy", "Starsailor"},
	}
	for _, c := range cases {
		gotTitle, gotArtist := splitVideoTitle(c.title, c.channel)
		if gotTitle != c.wantTitle || gotArtist != c.wantArtist {
			t.Errorf("splitVideoTitle(%q, %q) = (%q, %q), want (%q, %q)", c.title, c.channel, gotTitle, gotArtist, c.wantTitle, c.wantArtist)
		}
	}
}

func TestExtractYtInitialDataAndTrackParsing(t *testing.T) {
	html := []byte(`<html><script>var ytInitialData = {"contents":{"twoColumnBrowseResultsRenderer":{}},"header":"ok"};</script><script>"INNERTUBE_API_KEY":"AIzaTestKey123"</script></html>`)
	data, err := extractYtInitialData(html)
	if err != nil || data["header"] != "ok" {
		t.Fatalf("extractYtInitialData = (%v, %v), want header=ok", data, err)
	}
	if key := extractInnertubeAPIKey(html); key != "AIzaTestKey123" {
		t.Fatalf("extractInnertubeAPIKey = %q, want AIzaTestKey123", key)
	}

	item := map[string]any{
		"playlistVideoRenderer": map[string]any{
			"title": map[string]any{
				"runs": []any{map[string]any{"text": "Radiohead - Creep (Official Video)"}},
			},
			"shortBylineText": map[string]any{
				"runs": []any{map[string]any{"text": "Radiohead"}},
			},
			"lengthSeconds": "238",
		},
	}
	tr, ok := extractVideoTrack(item)
	if !ok || tr.Title != "Creep" || tr.Artist != "Radiohead" {
		t.Fatalf("extractVideoTrack = (%+v, %v), want Creep by Radiohead", tr, ok)
	}

	cont := map[string]any{
		"continuationItemRenderer": map[string]any{
			"continuationEndpoint": map[string]any{
				"continuationCommand": map[string]any{"token": "tok-next-page"},
			},
		},
	}
	if tok := extractContinuationToken(cont); tok != "tok-next-page" {
		t.Fatalf("extractContinuationToken = %q, want tok-next-page", tok)
	}
}
