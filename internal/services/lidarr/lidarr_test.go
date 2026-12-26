package lidarr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/matching"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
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

func setupLidarrTestDB(t *testing.T, plexURL string) (*db.User, int64, *notifications.Store, *Service) {
	t.Helper()
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	user, err := db.CreateUser(sqlDB, "plex-u1", "tester", "tok-1", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := db.AddUserServer(sqlDB, user.ID, "Music Server", "client-1", plexURL, "1", "Music", "", true); err != nil {
		t.Fatalf("AddUserServer: %v", err)
	}
	pl, err := db.CreatePlaylistRowForServer(sqlDB, user.ID, "client-1", "plex-pl-1", "Mix", "spotify", "")
	if err != nil {
		t.Fatalf("CreatePlaylistRowForServer: %v", err)
	}
	if err := db.AddMissingTracks(sqlDB, user.ID, pl.ID, []db.NewMissingTrack{{
		Title: "One More Time", Artist: "Daft Punk", Album: "Discovery", Position: 0, Source: "spotify",
	}}); err != nil {
		t.Fatalf("AddMissingTracks: %v", err)
	}
	missing, err := db.GetUserMissingTracks(sqlDB, user.ID)
	if err != nil || len(missing) != 1 {
		t.Fatalf("GetUserMissingTracks: %+v, %v", missing, err)
	}

	notifs := notifications.NewStore()
	svc := New(Config{}, sqlDB, notifs)
	svc.scanDebounce = 5 * time.Millisecond
	svc.webhookPollWait = 10 * time.Millisecond
	svc.webhookMaxAttempts = 3
	svc.initialPollWait = 20 * time.Millisecond
	svc.initialMaxAttempts = 2
	return user, missing[0].ID, notifs, svc
}

func fakePlexMusicServer(t *testing.T, ready *atomic.Bool, scanned *atomic.Int32, addedToPlaylist *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/library/sections/1/refresh":
			scanned.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/playlists/plex-pl-1/items":
			addedToPlaylist.Add(1)
			_, _ = w.Write([]byte(`{"MediaContainer":{"leafCountAdded":1}}`))
		case r.URL.Path == "/playlists/plex-pl-1/items":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
		case r.URL.Path == "/library/sections/1/all" || r.URL.Path == "/hubs/search":
			if ready.Load() {
				_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"rk-101","title":"One More Time","grandparentTitle":"Daft Punk","parentTitle":"Discovery","duration":320000,"Media":[{"Part":[{"file":"/music/Daft Punk/Discovery/01 - One More Time.flac"}]}]}],"Hub":[{"type":"track","Metadata":[{"ratingKey":"rk-101","title":"One More Time","grandparentTitle":"Daft Punk","parentTitle":"Discovery","duration":320000}]}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[],"Hub":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
		}
	}))
}

func TestHandleImportWebhookMatchesAndReconciles(t *testing.T) {
	var ready atomic.Bool
	var scanned, added atomic.Int32
	plexSrv := fakePlexMusicServer(t, &ready, &scanned, &added)
	defer plexSrv.Close()

	user, missingID, notifs, svc := setupLidarrTestDB(t, plexSrv.URL)
	if err := db.UpsertLidarrRequest(svc.db, db.LidarrRequest{
		UserID: user.ID, MissingTrackID: missingID,
		ArtistID: 7, AlbumID: 42, ArtistName: "Daft Punk", AlbumTitle: "Discovery", TrackTitle: "One More Time",
	}); err != nil {
		t.Fatalf("UpsertLidarrRequest: %v", err)
	}

	ready.Store(true)
	matched := svc.HandleImportWebhook(WebhookPayload{
		EventType: "Download",
		Artist: &struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
			Path string `json:"path"`
		}{ID: 7, Name: "Daft Punk", Path: "/music/Daft Punk"},
		Album: &struct {
			ID    int    `json:"id"`
			Title string `json:"title"`
		}{ID: 42, Title: "Discovery"},
		TrackFiles: []struct {
			Path string `json:"path"`
		}{{Path: "/music/Daft Punk/Discovery/01 - One More Time.flac"}},
	})
	if matched != 1 {
		t.Fatalf("HandleImportWebhook matched = %d, want 1", matched)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := svc.WaitPending(ctx); err != nil {
		t.Fatalf("WaitPending: %v", err)
	}
	if scanned.Load() < 1 {
		t.Fatalf("expected Plex library scan on webhook, got %d", scanned.Load())
	}
	if added.Load() != 1 {
		t.Fatalf("expected track inserted into Plex playlist, got %d", added.Load())
	}
	remaining, err := db.GetUserMissingTracks(svc.db, user.ID)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("missing tracks after webhook = %+v (err=%v), want empty", remaining, err)
	}
	reqs, err := db.GetActiveLidarrRequests(svc.db, 24*time.Hour)
	if err != nil || len(reqs) != 0 {
		t.Fatalf("lidarr_requests after webhook = %+v (err=%v), want empty", reqs, err)
	}
	if len(notifs.List(user.ID)) == 0 {
		t.Fatalf("expected success notification after webhook reconcile")
	}
}

func TestCheckPendingFallbackMatchesAndExpires(t *testing.T) {
	var ready atomic.Bool
	var scanned, added atomic.Int32
	plexSrv := fakePlexMusicServer(t, &ready, &scanned, &added)
	defer plexSrv.Close()

	user, missingID, notifs, svc := setupLidarrTestDB(t, plexSrv.URL)

	if err := db.UpsertLidarrRequest(svc.db, db.LidarrRequest{
		UserID: user.ID, MissingTrackID: missingID,
		ArtistID: 7, AlbumID: 42, ArtistName: "Daft Punk", AlbumTitle: "Discovery", TrackTitle: "One More Time",
		CreatedAt: time.Now().Add(-25 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatalf("UpsertLidarrRequest: %v", err)
	}
	svc.CheckPending()
	if active, _ := db.GetActiveLidarrRequests(svc.db, 48*time.Hour); len(active) != 0 {
		t.Fatalf("expired request not cleared: %+v", active)
	}
	if list := notifs.List(user.ID); len(list) != 1 || list[0].Status != notifications.StatusError {
		t.Fatalf("expected expiry error notification, got %+v", list)
	}

	if err := db.UpsertLidarrRequest(svc.db, db.LidarrRequest{
		UserID: user.ID, MissingTrackID: missingID,
		ArtistID: 7, AlbumID: 42, ArtistName: "Daft Punk", AlbumTitle: "Discovery", TrackTitle: "One More Time",
	}); err != nil {
		t.Fatalf("UpsertLidarrRequest: %v", err)
	}
	ready.Store(true)
	svc.CheckPending()
	if added.Load() != 1 {
		t.Fatalf("fallback CheckPending did not insert matched track, added=%d", added.Load())
	}
	if rem, _ := db.GetUserMissingTracks(svc.db, user.ID); len(rem) != 0 {
		t.Fatalf("missing tracks after fallback = %+v, want empty", rem)
	}
}

func TestTrackSearchWakesImmediatelyOnWebhook(t *testing.T) {
	var ready atomic.Bool
	var scanned, added atomic.Int32
	plexSrv := fakePlexMusicServer(t, &ready, &scanned, &added)
	defer plexSrv.Close()

	lidarrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"completed"}`))
	}))
	defer lidarrSrv.Close()

	user, missingID, notifs, svc := setupLidarrTestDB(t, plexSrv.URL)
	svc.SetConfig(lidarrSrv.URL, "k")
	svc.initialPollWait = 5 * time.Second

	notif := notifs.Add(user.ID, notifications.TypeLidarr, "One More Time", "searching", notifications.StatusInProgress, nil)
	done := make(chan struct{})
	go func() {
		svc.TrackSearch(TrackRequest{
			UserID: user.ID, NotificationID: notif.ID, CommandID: 1,
			ArtistID: 7, AlbumID: 42, ArtistName: "Daft Punk", AlbumTitle: "Discovery", TrackTitle: "One More Time",
			Reconcile: matching.ReconcileTarget{
				MissingTrackID: missingID, ServerURL: plexSrv.URL, PlexToken: "tok-1",
				LibraryID: "1", ServerClientID: "client-1",
			},
		})
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !svc.hasWaiter(missingID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	ready.Store(true)
	svc.HandleImportWebhook(WebhookPayload{
		EventType: "Download",
		Album: &struct {
			ID    int    `json:"id"`
			Title string `json:"title"`
		}{ID: 42, Title: "Discovery"},
	})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TrackSearch did not wake immediately on webhook")
	}
	if added.Load() != 1 {
		t.Fatalf("expected track inserted after webhook wake, added=%d", added.Load())
	}
}
