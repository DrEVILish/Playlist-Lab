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
