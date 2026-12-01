package musicbrainz

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/drevilish/playlist-lab/internal/db"
)

func TestMusicBrainzLiveClassificationAndCache(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "mb.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/isrc/USLIVE000001":
			_, _ = w.Write([]byte(`{"recordings":[{"disambiguation":"","releases":[{"release-group":{"secondary-types":["Live"]}}]}]}`))
		case "/isrc/USSTD0000001":
			_, _ = w.Write([]byte(`{"recordings":[{"disambiguation":"","releases":[{"release-group":{"secondary-types":[]}},{"release-group":{"secondary-types":["Live"]}}]}]}`))
		case "/recording/11111111-1111-1111-1111-111111111111":
			_, _ = w.Write([]byte(`{"disambiguation":"live at Wembley, 1986","releases":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(sqlDB, "test")
	c.apiBase = srv.URL
	c.minInterval = 0

	// 1. Live ISRC detected and cached on second call.
	live, found := c.IsLiveByISRC(context.Background(), "uslive000001")
	if !found || !live {
		t.Fatalf("IsLiveByISRC(USLIVE000001) = (%t, %t), want (true, true)", live, found)
	}
	hitsAfterFirst := hits.Load()
	live2, found2 := c.IsLiveByISRC(context.Background(), "USLIVE000001")
	if !found2 || !live2 {
		t.Fatalf("cached IsLiveByISRC = (%t, %t), want (true, true)", live2, found2)
	}
	if hits.Load() != hitsAfterFirst {
		t.Fatalf("expected SQLite cache hit, got %d HTTP calls (was %d)", hits.Load(), hitsAfterFirst)
	}

	// 2. Studio recording that also appears on a live release is NOT flagged live.
	live, found = c.IsLiveByISRC(context.Background(), "USSTD0000001")
	if !found || live {
		t.Fatalf("IsLiveByISRC(USSTD0000001) = (%t, %t), want (false, true)", live, found)
	}

	// 3. MBID with "live" disambiguation is flagged live.
	live, found = c.IsLiveByMBID(context.Background(), "11111111-1111-1111-1111-111111111111")
	if !found || !live {
		t.Fatalf("IsLiveByMBID(live) = (%t, %t), want (true, true)", live, found)
	}

	// 4. 404 is cached as (false, false).
	live, found = c.IsLiveByISRC(context.Background(), "UNKNOWN12345")
	if found || live {
		t.Fatalf("IsLiveByISRC(404) = (%t, %t), want (false, false)", live, found)
	}
}
