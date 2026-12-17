package handlers

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

func TestSmartPlaylistFormPreviewAndCreate(t *testing.T) {
	var createdQuery string
	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"mach-1"}}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/library/sections/"):
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":42,"Metadata":[{"ratingKey":"t1","title":"Paranoid Android","grandparentTitle":"Radiohead","parentTitle":"OK Computer"}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/playlists":
			createdQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"smart-1","title":"Unplayed Rock","smart":true}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexSrv.Close()

	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedUserServer(t, sqlDB, user.ID, plexSrv.URL)

	h := &PlaylistsHandler{
		DB:            sqlDB,
		PlexAuth:      &auth.PlexClient{ClientID: "cid"},
		Tmpl:          nopTemplates(),
		Notifications: notifications.NewStore(),
	}

	// 1. Form renders modal
	formRouter := testRouter(sqlDB, http.MethodGet, "/playlists/smart/form", h.smartPlaylistForm)
	rec := authedRequest(t, sqlDB, formRouter, user, http.MethodGet, "/playlists/smart/form", "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "New smart playlist") {
		t.Fatalf("form status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Preview returns live count + sample track
	prevRouter := testRouter(sqlDB, http.MethodPost, "/playlists/smart/preview", h.previewSmartPlaylist)
	form := url.Values{
		"matchMode": {"all"},
		"ruleField": {"artist.genre", "track.viewCount"},
		"ruleOp":    {"is", "is"},
		"ruleValue": {"Rock", "0"},
		"sort":      {"random"},
	}
	rec = authedRequest(t, sqlDB, prevRouter, user, http.MethodPost, "/playlists/smart/preview", form.Encode(), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "42 matching tracks") || !strings.Contains(rec.Body.String(), "Paranoid Android") {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Create posts smart=1 to Plex and redirects home
	createRouter := testRouter(sqlDB, http.MethodPost, "/playlists/smart", h.createSmartPlaylist)
	form.Set("title", "Unplayed Rock")
	form.Set("limit", "50")
	rec = authedRequest(t, sqlDB, createRouter, user, http.MethodPost, "/playlists/smart", form.Encode(), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK || rec.Header().Get("HX-Redirect") != "/" {
		t.Fatalf("create status=%d redirect=%q body=%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body.String())
	}
	if !strings.Contains(createdQuery, "smart=1") || !strings.Contains(createdQuery, "mach-1") {
		t.Fatalf("plex create query = %q, want smart=1 and mach-1", createdQuery)
	}
}

func TestSmartPlaylistPageAndNestedRuleGroupSpecJSON(t *testing.T) {
	var createdQuery string
	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"mach-2"}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/genre"):
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"title":"Indie"},{"title":"Rock"}]}}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/library/sections/"):
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/playlists":
			createdQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"smart-2","title":"Nested Mix","smart":true}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexSrv.Close()

	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	seedUserServer(t, sqlDB, user.ID, plexSrv.URL)

	h := &PlaylistsHandler{
		DB:            sqlDB,
		PlexAuth:      &auth.PlexClient{ClientID: "cid"},
		Tmpl:          nopTemplates(),
		Notifications: notifications.NewStore(),
	}

	// Full Plex-style builder page loads library genres into datalist.
	pageRouter := testRouter(sqlDB, http.MethodGet, "/playlists/smart", h.smartPlaylistPage)
	rec := authedRequest(t, sqlDB, pageRouter, user, http.MethodGet, "/playlists/smart", "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Indie") || !strings.Contains(rec.Body.String(), "+ Add Rule Group") {
		t.Fatalf("page status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Posting nested specJSON compiles push=1 ... or=1 ... pop=1 into smart=1 URI.
	createRouter := testRouter(sqlDB, http.MethodPost, "/playlists/smart", h.createSmartPlaylist)
	specJSON := `{"title":"Nested Mix","sort":"random","limit":50,"root":{"matchMode":"all","rules":[{"field":"track.userRating","op":"gte","value":"4"}],"groups":[{"matchMode":"any","rules":[{"field":"artist.genre","op":"is","value":"Rock"},{"field":"artist.genre","op":"is","value":"Indie"}]}]}}`
	body := url.Values{"title": {"Nested Mix"}, "specJSON": {specJSON}}.Encode()
	rec = authedRequest(t, sqlDB, createRouter, user, http.MethodPost, "/playlists/smart", body, "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK || rec.Header().Get("HX-Redirect") != "/" {
		t.Fatalf("create status=%d redirect=%q body=%s", rec.Code, rec.Header().Get("HX-Redirect"), rec.Body.String())
	}
	unescaped, _ := url.QueryUnescape(createdQuery)
	if !strings.Contains(unescaped, "smart=1") || !strings.Contains(unescaped, "push=1&artist.genre=Rock&or=1&artist.genre=Indie&pop=1") {
		t.Fatalf("createdQuery = %q, want nested push/or/pop smart=1 URI", unescaped)
	}
}
