package plex

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSmartSuggestTokenIsolationAndCacheCap(t *testing.T) {
	suggestCacheMu.Lock()
	suggestCache = map[string]suggestCacheEntry{}
	suggestCacheMu.Unlock()

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		tok := r.Header.Get("X-Plex-Token")
		title := "Owner Artist"
		if tok == "restricted-token" {
			title = "Kid Artist"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"MediaContainer": map[string]any{
				"totalSize": 1,
				"Metadata":  []map[string]any{{"title": title}},
			},
		})
	}))
	defer srv.Close()

	owner := NewClient(srv.URL, "owner-token", "cid", "Playlist Lab")
	restricted := NewClient(srv.URL, "restricted-token", "cid", "Playlist Lab")

	gotOwner, err := owner.SuggestSmartValues("1", "artist.title", "artist", 10)
	if err != nil || len(gotOwner) != 1 || gotOwner[0] != "Owner Artist" {
		t.Fatalf("owner suggest = %v, err = %v", gotOwner, err)
	}
	gotRestricted, err := restricted.SuggestSmartValues("1", "artist.title", "artist", 10)
	if err != nil || len(gotRestricted) != 1 || gotRestricted[0] != "Kid Artist" {
		t.Fatalf("restricted suggest = %v, err = %v (must not leak owner cache)", gotRestricted, err)
	}

	// Concurrent cold-cache requests for the same key should coalesce into 1 fetch.
	var fetches atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = loadSuggestCached("coalesce-key", func() ([]suggestItem, bool, error) {
				fetches.Add(1)
				return prepareSuggestItems([]string{"Alpha", "Beta"}), true, nil
			})
		}()
	}
	wg.Wait()
	if fetches.Load() != 1 {
		t.Fatalf("expected 1 coalesced fetch, got %d", fetches.Load())
	}

	// Cache size cap must stay <= maxSuggestCacheEntries.
	for i := 0; i < maxSuggestCacheEntries+10; i++ {
		setSuggestCache("cap-key-"+strconv.Itoa(i), prepareSuggestItems([]string{"X"}))
	}
	suggestCacheMu.RLock()
	n := len(suggestCache)
	suggestCacheMu.RUnlock()
	if n > maxSuggestCacheEntries {
		t.Fatalf("suggestCache grew to %d entries, want <= %d", n, maxSuggestCacheEntries)
	}
}
