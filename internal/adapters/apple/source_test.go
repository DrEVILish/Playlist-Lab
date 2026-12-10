package apple

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseAppleSSRHTML(t *testing.T) {
	html := `<!doctype html><html><head>
		<script type="application/json" id="serialized-server-data">{
			"data": [{
				"data": {
					"sections": [
						{
							"itemKind": "containerDetailHeaderLockup",
							"items": [{
								"title": "Disney Hits",
								"artwork": {"dictionary": {"url": "https://is1-ssl.mzstatic.com/image/thumb/cover.png/{w}x{h}bb.{f}"}}
							}]
						},
						{
							"itemKind": "trackLockup",
							"items": [
								{
									"title": "You're Welcome",
									"artistName": "Dwayne Johnson",
									"tertiaryLinks": [{"title": "Moana"}]
								},
								{
									"title": "Let It Go",
									"artistName": "Idina Menzel"
								},
								{
									"title": "",
									"artistName": "Ignored"
								}
							]
						}
					]
				}
			}]
		}</script>
	</head></html>`

	info, tracks, err := parseAppleSSRHTML(html, "https://music.apple.com/gb/playlist/disney-hits/pl.17a41e613df44c0ab2c0fcb49bda1e5f")
	if err != nil {
		t.Fatalf("parseAppleSSRHTML failed: %v", err)
	}
	if info.ID != "apple-pl.17a41e613df44c0ab2c0fcb49bda1e5f" || info.Name != "Disney Hits" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if info.CoverURL != "https://is1-ssl.mzstatic.com/image/thumb/cover.png/600x600bb.jpg" {
		t.Fatalf("unexpected CoverURL: %q", info.CoverURL)
	}
	if len(tracks) != 2 || tracks[0].Title != "You're Welcome" || tracks[0].Artist != "Dwayne Johnson" || tracks[0].Album != "Moana" {
		t.Fatalf("unexpected tracks[0]: %+v", tracks)
	}
	if tracks[1].Album != "" {
		t.Fatalf("expected empty album on second track, got %+v", tracks[1])
	}

	if _, _, err := parseAppleSSRHTML("<html></html>", "https://music.apple.com/gb/playlist/x/pl.1"); err == nil || !strings.Contains(err.Error(), "serialized-server-data") {
		t.Fatalf("expected missing serialized-server-data error, got %v", err)
	}
}

func TestFetchTracks_SSRFRejectsNonAppleURL(t *testing.T) {
	src := &Source{httpClient: http.DefaultClient}
	for _, bad := range []string{
		"http://music.apple.com/gb/playlist/x/pl.1",
		"https://evil.example.com/gb/playlist/x/pl.1",
		"https://user@music.apple.com/gb/playlist/x/pl.1",
	} {
		if _, _, err := src.FetchTracks(context.Background(), bad, 1); err == nil {
			t.Fatalf("expected FetchTracks to reject %q", bad)
		}
	}
}

func TestNewSource_BlocksDisallowedRedirect(t *testing.T) {
	redirected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)
	}))
	defer redirected.Close()

	src := NewSource()
	req, err := http.NewRequest(http.MethodGet, redirected.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.httpClient.Do(req); err == nil {
		t.Fatal("expected NewSource httpClient CheckRedirect to block redirect to evil.example.com")
	}
}
