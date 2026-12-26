package handlers

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/deemix"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/session"
)

func TestDownloadsHandlerRequiresAuth(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer sqlDB.Close()

	mw := &auth.Middleware{DB: sqlDB, Store: session.NewStore(sqlDB)}
	h := &DownloadsHandler{DB: sqlDB, Notifications: notifications.NewStore(), Deemix: deemix.New(deemix.Config{}, nil, nil)}
	r := chi.NewRouter()
	r.Use(mw.WithSession)
	RegisterDownloads(r, mw, h)

	req := httptest.NewRequest(http.MethodPost, "/downloads/queue", strings.NewReader("url=https://www.deezer.com/track/1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /downloads/queue = %d, want 401", rec.Code)
	}
}

func TestPendingFileStoreEvictionAndOwnership(t *testing.T) {
	store := newPendingFileStore()
	var ids []string
	for i := 0; i < maxPendingFilesPerUser+1; i++ {
		ids = append(ids, store.New(1, "list.csv", "List", []adapters.TrackInfo{{Title: "Song", Artist: "Artist"}}))
	}
	if _, ok := store.Get(ids[0], 1); ok {
		t.Fatal("expected oldest pending upload to be evicted once maxPendingFilesPerUser exceeded")
	}
	latest := ids[len(ids)-1]
	if _, ok := store.Get(latest, 2); ok {
		t.Fatal("expected another user not to access user 1's pending upload")
	}
	if p, ok := store.Take(latest, 1); !ok || p.Name != "List" {
		t.Fatalf("expected user 1 to take pending upload, got (%v, %v)", p, ok)
	}
	if _, ok := store.Get(latest, 1); ok {
		t.Fatal("expected Take to remove pending upload")
	}
}
