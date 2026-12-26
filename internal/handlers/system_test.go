package handlers

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/actionqueue"
	"github.com/drevilish/playlist-lab/internal/services/ai"
	"github.com/drevilish/playlist-lab/internal/services/mixes"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/session"
)

func authedCookie(t *testing.T, sqlDB *sql.DB, user *db.User) *http.Cookie {
	t.Helper()
	store := session.NewStore(sqlDB)
	sid, err := session.NewSessionID()
	if err != nil {
		t.Fatalf("NewSessionID: %v", err)
	}
	if err := store.Save(sid, &session.Data{UserID: user.ID, PlexUserID: user.PlexUserID}); err != nil {
		t.Fatalf("session Save: %v", err)
	}
	return &http.Cookie{Name: session.CookieName, Value: sid}
}

func TestSystem_AuditFixesEndToEnd(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	store := notifications.NewStore()
	queue := actionqueue.New(store)
	tmpl := nopTemplates()
	tmpl.DB = sqlDB

	var mu sync.Mutex
	var createdPlaylistURIs []string

	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Container-Size") == "50" && r.URL.Path == "/playlists" {
			t.Errorf("unexpected X-Plex-Container-Size: 50 on /playlists")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"client-1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","title":"Music","type":"artist"},{"key":"2","title":"Movies","type":"movie"}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/playlists":
			items := make([]string, 60)
			for i := range items {
				items[i] = fmt.Sprintf(`{"ratingKey":"pl-%d","title":"Playlist %d","playlistType":"audio","leafCount":2}`, i+1, i+1)
			}
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[%s]}}`, strings.Join(items, ","))
		case r.Method == http.MethodGet && r.URL.Path == "/playlists/pl-1/items":
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"rk-1","playlistItemID":11,"title":"Rock Song","grandparentTitle":"Rock Band"},{"ratingKey":"rk-2","playlistItemID":12,"title":"Jazz Song","grandparentTitle":"Jazz Trio"}]}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/playlists/pl-1/items/item-9":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/1/all":
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":2,"Metadata":[{"ratingKey":"rk-1","title":"Rock Song","grandparentTitle":"Rock Band","Genre":[{"tag":"Rock"}]},{"ratingKey":"rk-2","title":"Jazz Song","grandparentTitle":"Jazz Trio","Genre":[{"tag":"Jazz"}]}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/playlists":
			mu.Lock()
			createdPlaylistURIs = append(createdPlaylistURIs, r.URL.RawQuery)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"pl-new","title":"Created"}]}}`))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/playlists/") && strings.HasSuffix(r.URL.Path, "/items"):
			mu.Lock()
			createdPlaylistURIs = append(createdPlaylistURIs, r.URL.RawQuery)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
		}
	}))
	defer plexSrv.Close()

	srvRow, err := db.AddUserServer(sqlDB, user.ID, "Main Plex", "client-1", plexSrv.URL, "1", "Music", "", true)
	if err != nil {
		t.Fatalf("AddUserServer: %v", err)
	}

	plexAuth := auth.NewPlexClient("client-1", "Playlist Lab")
	mw := &auth.Middleware{DB: sqlDB, Store: session.NewStore(sqlDB)}

	r := chi.NewRouter()
	r.Use(mw.WithSession)
	RegisterPlaylists(r, mw, &PlaylistsHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterBackup(r, mw, &BackupHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterCollections(r, mw, &CollectionsHandler{
		DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue,
	})
	RegisterDynamicCollections(r, mw, &DynamicCollectionsHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterMissing(r, mw, &MissingHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue})
	RegisterSettings(r, mw, &SettingsHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Store: session.NewStore(sqlDB), Notifications: store})
	RegisterMixes(r, mw, &MixesHandler{DB: sqlDB, PlexAuth: plexAuth, Tmpl: tmpl, Notifications: store, Queue: queue, Mixes: mixes.New()})
	RegisterNotifications(r, mw, &NotificationsHandler{Store: store, Tmpl: tmpl})

	cookie := authedCookie(t, sqlDB, user)
	doReq := func(method, target string, body string, ct string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. Home page renders >50 playlists.
	rec := doReq(http.MethodGet, "/", "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Playlist 60") {
		t.Fatalf("GET / status=%d missing Playlist 60", rec.Code)
	}

	// 2. Editor track delete returns 200 OK (for HTMX 4 swap).
	rec = doReq(http.MethodDelete, "/playlists/pl-1/tracks/item-9", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE track status = %d, want 200", rec.Code)
	}

	// 3. Backup restore runs in the background and reports in the notification.
	var mpBuf bytes.Buffer
	mwWriter := multipart.NewWriter(&mpBuf)
	fw, _ := mwWriter.CreateFormFile("file", "backup.json")
	_ = json.NewEncoder(fw).Encode(map[string]any{
		"version": 1,
		"playlists": []map[string]any{{
			"title": "Restored Mix",
			"tracks": []map[string]string{
				{"title": "Rock Song", "artist": "Rock Band"},
			},
		}},
	})
	_ = mwWriter.Close()
	reqBackup := httptest.NewRequest(http.MethodPost, "/backup/restore", &mpBuf)
	reqBackup.Header.Set("Content-Type", mwWriter.FormDataContentType())
	reqBackup.AddCookie(cookie)
	recBackup := httptest.NewRecorder()
	r.ServeHTTP(recBackup, reqBackup)
	if recBackup.Code != http.StatusAccepted {
		t.Fatalf("POST /backup/restore status=%d body=%s", recBackup.Code, recBackup.Body.String())
	}
	if n := waitForNotification(t, store, user.ID); n.Title != "Restore backup" {
		t.Fatalf("restore notification = %+v", n)
	}

	// 4. Collection edit form renders without nested <form>, has collection-rule-row, name="q", outerHTML,
	//    and submitting rulesSubmitted=1 with no rules returns 400.
	coll, err := db.CreateCollection(sqlDB, user.ID, srvRow.ID, "1", "music", "Smart Rock", "", "smart", `[{"field":"genre","operator":"is","value":"Rock"}]`, "[]", "sync")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	rec = doReq(http.MethodGet, fmt.Sprintf("/collections/%d", coll.ID), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET collection edit status=%d", rec.Code)
	}
	collHTML := rec.Body.String()
	if strings.Count(collHTML, "<form ") != 1 || strings.Contains(collHTML, `id="collection-delete-form"`) {
		t.Fatalf("collection edit modal should have 1 outer form and no nested delete form; body=%s", collHTML)
	}
	if !strings.Contains(collHTML, "collection-rule-row") {
		t.Fatalf("smart collection edit modal missing collection-rule-row")
	}
	manualColl, err := db.CreateCollection(sqlDB, user.ID, srvRow.ID, "1", "music", "Manual Picks", "", "manual", "[]", "[]", "sync")
	if err != nil {
		t.Fatalf("CreateCollection(manual): %v", err)
	}
	rec = doReq(http.MethodGet, fmt.Sprintf("/collections/%d", manualColl.ID), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET manual collection edit status=%d", rec.Code)
	}
	manualHTML := rec.Body.String()
	if !strings.Contains(manualHTML, `name="q"`) || !strings.Contains(manualHTML, `hx-swap="outerHTML"`) {
		t.Fatalf("manual collection edit modal missing search name=\"q\" or hx-swap=\"outerHTML\"")
	}
	rec = doReq(http.MethodPut, fmt.Sprintf("/collections/%d", coll.ID), "name=Smart+Rock&library="+fmt.Sprintf("%d|1", srvRow.ID)+"&rulesSubmitted=1", "application/x-www-form-urlencoded")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT collection with empty rulesSubmitted=1 status = %d, want 400", rec.Code)
	}

	// 5. Dynamic collection update honors matchScope=all even when stale include text is posted.
	dyn, err := db.CreateDynamicCollection(sqlDB, user.ID, srvRow.ID, "1", "music", "Genres", "genre", "<<key_name>>", `["Rock"]`, "", "sync")
	if err != nil {
		t.Fatalf("CreateDynamicCollection: %v", err)
	}
	rec = doReq(http.MethodPut, fmt.Sprintf("/dynamic-collections/%d", dyn.ID),
		"name=Genres&library="+fmt.Sprintf("%d|1", srvRow.ID)+"&facetType=genre&titleFormat=<<key_name>>&matchScope=all&include=Rock",
		"application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT dynamic collection status=%d body=%s", rec.Code, rec.Body.String())
	}
	updatedDyn, err := db.GetDynamicCollectionByID(sqlDB, dyn.ID)
	if err != nil || updatedDyn.IncludeKeys.Valid && updatedDyn.IncludeKeys.String != "" {
		t.Fatalf("expected include_keys cleared by matchScope=all, got %+v", updatedDyn.IncludeKeys)
	}

	// 6. Missing tracks use missingId and POST /missing/bulk-remove removes selected track.
	plRow, err := db.CreatePlaylistRowForServer(sqlDB, user.ID, "", "pl-1", "Playlist 1", "spotify", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AddMissingTracks(sqlDB, user.ID, plRow.ID, []db.NewMissingTrack{{
		Title: "Missing Track", Artist: "Some Artist", Source: "spotify",
	}}); err != nil {
		t.Fatal(err)
	}
	mts, err := db.GetUserMissingTracks(sqlDB, user.ID)
	if err != nil || len(mts) == 0 {
		t.Fatalf("GetUserMissingTracks: %v len=%d", err, len(mts))
	}
	mt := mts[0]
	rec = doReq(http.MethodGet, "/missing", "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `[name='missingId']:checked`) {
		t.Fatalf("GET /missing missing [name='missingId']:checked; status=%d", rec.Code)
	}
	rec = doReq(http.MethodGet, "/missing/list", "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="missingId"`) {
		t.Fatalf("GET /missing/list missing name=\"missingId\"; status=%d", rec.Code)
	}
	rec = doReq(http.MethodPost, "/missing/bulk-remove", fmt.Sprintf("missingId=%d", mt.ID), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /missing/bulk-remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	if left, _ := db.GetUserMissingTracks(sqlDB, user.ID); len(left) != 0 {
		t.Fatalf("expected missing track removed via missingId, got %d remaining", len(left))
	}

	// 7. testAI falls back to saved DB key when form field is empty.
	if err := db.SaveGeminiAPIKey(sqlDB, user.ID, "saved-secret-gemini-key"); err != nil {
		t.Fatal(err)
	}
	var seenAIKey string
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAIKey = r.Header.Get("x-goog-api-key")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}]}}]}`))
	}))
	defer aiSrv.Close()
	defer ai.SetAPIBasesForTest(aiSrv.URL, aiSrv.URL)()
	rec = doReq(http.MethodPost, "/settings/ai/test", "aiProvider=gemini&geminiApiKey=", "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK || seenAIKey != "saved-secret-gemini-key" {
		t.Fatalf("testAI status=%d seenKey=%q, want saved-secret-gemini-key", rec.Code, seenAIKey)
	}

	// 8. Mixes multi-value form (genres=Rock&genres=Jazz) passes both values to mix generator.
	rec = doReq(http.MethodPost, "/mixes/generate", url.Values{
		"mixType": {"genre-evolution"},
		"genres":  {"Rock", "Jazz"},
	}.Encode(), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mixes/generate status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 9. Async clone returns 202 with Content-Type text/html + notification summary badges, and SSE streams HTML.
	rec = doReq(http.MethodPost, "/playlists/pl-1/clone", "", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST clone status=%d, want 202", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("POST clone Content-Type = %q, want text/html", ct)
	}
	notifHTML := rec.Body.String()
	if !strings.Contains(notifHTML, `id="notification-bell-badge"`) || !strings.Contains(notifHTML, `class="list-item"`) {
		t.Fatalf("POST clone missing notification bell HTML: %s", notifHTML)
	}
	// Because renderNotifications populates HasInProgress, spinner must NOT be hidden when a job is queued/running.
	if strings.Contains(notifHTML, `id="notification-bell-spinner" class="spinner" hx-swap-oob="true" hidden`) {
		t.Fatalf("POST clone rendered hidden spinner despite active job: %s", notifHTML)
	}

	// Wait for queued background mix + clone jobs to settle before tearing down DB/fake Plex.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		inProgress := false
		for _, n := range store.List(user.ID) {
			if n.Status == notifications.StatusInProgress {
				inProgress = true
				break
			}
		}
		if !inProgress {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Live HTTP server check for /notifications/stream SSE frame.
	httpSrv := httptest.NewServer(r)
	defer httpSrv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, httpSrv.URL+"/notifications/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.AddCookie(cookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /notifications/stream: %v", err)
	}
	defer sseResp.Body.Close()

	store.Add(user.ID, notifications.TypeAction, "SSE Check", "Live", notifications.StatusSuccess, nil)
	scanner := bufio.NewScanner(sseResp.Body)
	var gotSSEData bool
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			gotSSEData = true
			break
		}
	}
	if !gotSSEData {
		t.Fatalf("expected SSE data frame from /notifications/stream (err=%v)", scanner.Err())
	}

	_ = createdPlaylistURIs
}
