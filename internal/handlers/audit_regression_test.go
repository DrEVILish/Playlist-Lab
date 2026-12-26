package handlers

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

func TestMissingMediaListTargetsScopeAndRejectsCrossUserDelete(t *testing.T) {
	sqlDB := newTestDB(t)
	owner := newTestUser(t, sqlDB)
	other, err := db.CreateUser(sqlDB, "other-plex", "other", "tok2", "other@example.com")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	srv, err := db.AddUserServer(sqlDB, owner.ID, "Home", "client-1", "http://plex.invalid", "1", "Movies", "", true)
	if err != nil {
		t.Fatalf("AddUserServer: %v", err)
	}
	coll, err := db.CreateCollection(sqlDB, owner.ID, srv.ID, "1", "movie", "Top Movies", "", "tmdb", "[]", "[]", "sync")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	if err := db.ReplaceMissingCollectionItems(sqlDB, coll.ID, owner.ID, []db.NewMissingCollectionItem{{
		GuidKey: "tmdb://123", MediaType: "movie", Title: "Missing Film", Year: 2020,
	}}); err != nil {
		t.Fatalf("ReplaceMissingCollectionItems: %v", err)
	}
	items, err := db.GetUserMissingCollectionItems(sqlDB, owner.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("GetUserMissingCollectionItems = %v, %v", items, err)
	}

	h := &CollectionsHandler{DB: sqlDB, PlexAuth: auth.NewPlexClient("cid", "Playlist Lab"), Tmpl: nopTemplates(), Notifications: notifications.NewStore()}

	// Rendered partial must target closest .missing-tracks-scope, not the old broken #missing-row-<id>-content.
	getRouter := testRouter(sqlDB, http.MethodGet, "/collections/{id}/missing", h.missingListForCollection)
	rec := authedRequest(t, sqlDB, getRouter, owner, http.MethodGet, "/collections/1/missing", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET missing status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `hx-target="closest .missing-tracks-scope"`) {
		t.Fatalf("missing_media_list.html did not render closest .missing-tracks-scope target: %s", body)
	}
	if strings.Contains(body, `hx-target="#missing-row-`) {
		t.Fatalf("missing_media_list.html still contains broken #missing-row- target")
	}

	// Another user must not be able to delete owner's missing collection item.
	delRouter := testRouter(sqlDB, http.MethodDelete, "/collections/missing/{id}", h.removeMissingItem)
	delRec := authedRequest(t, sqlDB, delRouter, other, http.MethodDelete, "/collections/missing/1?collectionId=1", "", "")
	if delRec.Code != http.StatusNotFound {
		t.Fatalf("cross-user delete status = %d, want 404", delRec.Code)
	}
	still, _ := db.GetUserMissingCollectionItems(sqlDB, owner.ID)
	if len(still) != 1 {
		t.Fatalf("cross-user delete removed item; remaining = %d", len(still))
	}
}

func TestSettingsSaveAIPreservesExistingKeysWhenBlank(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	if err := db.SaveGeminiAPIKey(sqlDB, user.ID, "secret-gem"); err != nil {
		t.Fatalf("SaveGeminiAPIKey: %v", err)
	}
	if err := db.SaveGrokAPIKey(sqlDB, user.ID, "secret-grok"); err != nil {
		t.Fatalf("SaveGrokAPIKey: %v", err)
	}
	if err := db.SaveAIProvider(sqlDB, user.ID, "gemini"); err != nil {
		t.Fatalf("SaveAIProvider: %v", err)
	}

	h := &SettingsHandler{DB: sqlDB, Tmpl: nopTemplates(), Notifications: notifications.NewStore()}
	router := testRouter(sqlDB, http.MethodPost, "/settings/ai", h.saveAI)
	form := url.Values{"aiProvider": {"grok"}, "geminiApiKey": {""}, "grokApiKey": {""}}
	rec := authedRequest(t, sqlDB, router, user, http.MethodPost, "/settings/ai", form.Encode(), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusOK {
		t.Fatalf("saveAI status = %d, body = %s", rec.Code, rec.Body.String())
	}
	got, err := db.GetAISettings(sqlDB, user.ID)
	if err != nil {
		t.Fatalf("GetAISettings: %v", err)
	}
	if got.Provider != "grok" || got.GeminiAPIKey != "secret-gem" || got.GrokAPIKey != "secret-grok" {
		t.Fatalf("saveAI wiped existing keys: got %+v", got)
	}
}
