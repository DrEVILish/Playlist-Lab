package lidarr

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestSetConfigConcurrentWithRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	svc := New(Config{URL: srv.URL, APIKey: "initial-key"}, nil, nil)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			svc.SetConfig(srv.URL, "rotated-key")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			var out map[string]any
			if err := svc.do(http.MethodGet, "/system/status", nil, nil, &out); err != nil {
				t.Errorf("do failed: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestFindAlbumForArtist_WhitespaceAndExactPrecedence(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id":1,"title":"Discovery (Deluxe Edition)","artistId":10},
			{"id":2,"title":"Discovery","artistId":10}
		]`))
	}))
	defer srv.Close()

	svc := New(Config{URL: srv.URL, APIKey: "k"}, nil, nil)

	// Whitespace-only title must return (nil, nil) without querying or matching albums[0].
	alb, err := svc.FindAlbumForArtist(10, "   \t  ")
	if err != nil || alb != nil || hits != 0 {
		t.Fatalf("whitespace title: alb=%+v err=%v hits=%d, want nil/nil/0", alb, err, hits)
	}

	// Exact title must beat an earlier substring match.
	alb, err = svc.FindAlbumForArtist(10, "Discovery")
	if err != nil || alb == nil || alb.ID != 2 {
		t.Fatalf("exact match: alb=%+v err=%v, want ID 2", alb, err)
	}
}

func TestTriggerSearch_AlbumVsArtistPayload(t *testing.T) {
	var payloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloads = append(payloads, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":99}`))
	}))
	defer srv.Close()

	svc := New(Config{URL: srv.URL, APIKey: "k"}, nil, nil)

	if id, err := svc.TriggerSearch(10, 42); err != nil || id != 99 {
		t.Fatalf("TriggerSearch album: id=%d err=%v", id, err)
	}
	if id, err := svc.TriggerSearch(10, 0); err != nil || id != 99 {
		t.Fatalf("TriggerSearch artist: id=%d err=%v", id, err)
	}
	if len(payloads) != 2 {
		t.Fatalf("len(payloads) = %d, want 2", len(payloads))
	}
	if payloads[0]["name"] != "AlbumSearch" {
		t.Fatalf("payload[0].name = %v, want AlbumSearch", payloads[0]["name"])
	}
	if payloads[1]["name"] != "ArtistSearch" {
		t.Fatalf("payload[1].name = %v, want ArtistSearch", payloads[1]["name"])
	}
}
