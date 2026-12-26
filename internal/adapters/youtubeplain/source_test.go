package youtubeplain

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchTracksFailsWhenALaterPageFails(t *testing.T) {
	const page = `<script>var ytInitialData = {"contents":{"twoColumnBrowseResultsRenderer":{"tabs":[{"tabRenderer":{"content":{"sectionListRenderer":{"contents":[{"itemSectionRenderer":{"contents":[{"playlistVideoRenderer":{"title":{"runs":[{"text":"Creep"}]},"shortBylineText":{"runs":[{"text":"Radiohead - Topic"}]}}},{"continuationItemRenderer":{"continuationEndpoint":{"continuationCommand":{"token":"next"}}}}]}}]}}}}]}}};</script>"INNERTUBE_API_KEY":"key"`
	const second = `{"onResponseReceivedActions":[{"appendContinuationItemsAction":{"continuationItems":[{"playlistVideoRenderer":{"title":{"runs":[{"text":"Lucky"}]},"shortBylineText":{"runs":[{"text":"Radiohead - Topic"}]}}}]}}]}`
	for _, status := range []int{http.StatusOK, http.StatusBadGateway} {
		s := &Source{httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(second))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(page))}, nil
		})}}
		_, tracks, err := s.FetchTracks(context.Background(), "https://www.youtube.com/playlist?list=PL1", 1)
		if status == http.StatusOK && (err != nil || len(tracks) != 2) {
			t.Fatalf("got %d tracks, %v, want both pages", len(tracks), err)
		}
		if status != http.StatusOK && err == nil {
			t.Fatalf("failed second page returned %d tracks as if complete", len(tracks))
		}
	}
}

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

	newer := map[string]any{"continuationItemViewModel": map[string]any{"continuationCommand": map[string]any{
		"innertubeCommand": map[string]any{"continuationCommand": map[string]any{"token": "tok-newer"}},
	}}}
	if tok := extractContinuationToken(newer); tok != "tok-newer" {
		t.Fatalf("extractContinuationToken(newer shape) = %q, want tok-newer", tok)
	}
}

func TestFetchTracksContinuationEdgeCases(t *testing.T) {
	t.Run("missing API key fails instead of returning partial page 1", func(t *testing.T) {
		const pageNoKey = `<script>var ytInitialData = {"contents":{"twoColumnBrowseResultsRenderer":{"tabs":[{"tabRenderer":{"content":{"sectionListRenderer":{"contents":[{"itemSectionRenderer":{"contents":[{"playlistVideoRenderer":{"title":{"runs":[{"text":"Creep"}]},"shortBylineText":{"runs":[{"text":"Radiohead - Topic"}]}}},{"continuationItemViewModel":{"continuationCommand":{"innertubeCommand":{"continuationCommand":{"token":"next"}}}}}]}}]}}}}]}}};</script>`
		s := &Source{httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(pageNoKey))}, nil
		})}}
		if _, tracks, err := s.FetchTracks(context.Background(), "https://www.youtube.com/playlist?list=PL2", 1); err == nil {
			t.Fatalf("expected error when INNERTUBE_API_KEY missing, got %d tracks", len(tracks))
		}
	})

	t.Run("newer continuationItemViewModel paginates across pages", func(t *testing.T) {
		const page1 = `<script>var ytInitialData = {"contents":{"twoColumnBrowseResultsRenderer":{"tabs":[{"tabRenderer":{"content":{"sectionListRenderer":{"contents":[{"itemSectionRenderer":{"contents":[{"playlistVideoRenderer":{"title":{"runs":[{"text":"Creep"}]},"shortBylineText":{"runs":[{"text":"Radiohead - Topic"}]}}},{"continuationItemViewModel":{"continuationCommand":{"innertubeCommand":{"continuationCommand":{"token":"tok-2"}}}}}]}}]}}}}]}}};</script>"INNERTUBE_API_KEY":"key"`
		const page2 = `{"onResponseReceivedActions":[{"appendContinuationItemsAction":{"continuationItems":[{"playlistVideoRenderer":{"title":{"runs":[{"text":"Lucky"}]},"shortBylineText":{"runs":[{"text":"Radiohead - Topic"}]}}}]}}]}`
		s := &Source{httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(page2))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(page1))}, nil
		})}}
		_, tracks, err := s.FetchTracks(context.Background(), "https://www.youtube.com/playlist?list=PL3", 1)
		if err != nil || len(tracks) != 2 || tracks[0].Title != "Creep" || tracks[1].Title != "Lucky" {
			t.Fatalf("got %+v, %v, want 2 tracks across newer continuation shape", tracks, err)
		}
	})

	t.Run("private or deleted playlist with empty contents errors instead of empty success", func(t *testing.T) {
		const alertPage = `<script>var ytInitialData = {"alerts":[{"alertRenderer":{"type":"ERROR","text":{"simpleText":"This playlist does not exist."}}}]};</script>`
		s := &Source{httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(alertPage))}, nil
		})}}
		if _, tracks, err := s.FetchTracks(context.Background(), "https://www.youtube.com/playlist?list=PLdeleted", 1); err == nil {
			t.Fatalf("expected error on private/deleted playlist, got %d tracks", len(tracks))
		}
	})
}
