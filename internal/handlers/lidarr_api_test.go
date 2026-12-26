package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	deemixsvc "github.com/drevilish/playlist-lab/internal/services/deemix"
	lidarrsvc "github.com/drevilish/playlist-lab/internal/services/lidarr"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
	"github.com/drevilish/playlist-lab/internal/session"
	"github.com/drevilish/playlist-lab/templates"
)

func TestLidarrAPIAuthAndWebhookThroughCrossOriginProtection(t *testing.T) {
	lidarrSvc := lidarrsvc.New(lidarrsvc.Config{}, nil, nil)
	deemixSvc := deemixsvc.New(deemixsvc.Config{}, nil, nil)

	r := chi.NewRouter()
	RegisterLidarrAPI(r, &LidarrAPIHandler{Lidarr: lidarrSvc, Deemix: deemixSvc})
	handler := http.NewCrossOriginProtection().Handler(r)

	// Unconfigured key fails closed with 503.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/lidarr/deemix/status", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured key status = %d, want 503", rec.Code)
	}

	lidarrSvc.SetIntegrationKey("secret-integration-key")

	// Missing or wrong key returns 401.
	for _, hdr := range []string{"", "wrong-key"} {
		req := httptest.NewRequest(http.MethodGet, "/api/lidarr/deemix/status", nil)
		if hdr != "" {
			req.Header.Set("X-Api-Key", hdr)
		}
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("key %q status = %d, want 401", hdr, rec.Code)
		}
	}

	// X-Api-Key, Bearer, and Basic Auth password all authenticate cleanly.
	authCases := []func(*http.Request){
		func(r *http.Request) { r.Header.Set("X-Api-Key", "secret-integration-key") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer secret-integration-key") },
		func(r *http.Request) { r.SetBasicAuth("lidarr", "secret-integration-key") },
	}
	for i, apply := range authCases {
		req := httptest.NewRequest(http.MethodPost, "/api/lidarr/webhook", bytes.NewBufferString(`{"eventType":"Test"}`))
		req.Header.Set("Content-Type", "application/json")
		apply(req)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("auth case %d: status = %d, want 200 (body=%s)", i, rec.Code, rec.Body.String())
		}
	}

	// GET /api/lidarr/deemix/status reports unconfigured ARL cleanly.
	req := httptest.NewRequest(http.MethodGet, "/api/lidarr/deemix/status", nil)
	req.Header.Set("X-Api-Key", "secret-integration-key")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status endpoint = %d, want 200", rec.Code)
	}
	var st deemixsvc.AccountStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.ARLConfigured || st.OK {
		t.Fatalf("expected unconfigured ARL status, got %+v", st)
	}

	// GET /api/lidarr/deemix/downloads returns empty items array, and DELETE without uuid returns 400.
	req = httptest.NewRequest(http.MethodGet, "/api/lidarr/deemix/downloads", nil)
	req.Header.Set("X-Api-Key", "secret-integration-key")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("list downloads = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/lidarr/deemix/downloads", nil)
	req.Header.Set("X-Api-Key", "secret-integration-key")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete without uuid = %d, want 400", rec.Code)
	}
}

func TestAdminLidarrIntegrationKeyLifecycle(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	user, err := db.CreateUser(sqlDB, "plex-admin", "admin", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := db.AddAdmin(sqlDB, user.ID); err != nil {
		t.Fatalf("AddAdmin: %v", err)
	}

	tmpl, err := LoadTemplates(templates.FS)
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	tmpl.DB = sqlDB
	store := notifications.NewStore()
	sessStore := session.NewStore(sqlDB)
	mw := &auth.Middleware{DB: sqlDB, Store: sessStore}
	lidarrSvc := lidarrsvc.New(lidarrsvc.Config{}, sqlDB, store)

	r := chi.NewRouter()
	r.Use(mw.WithSession)
	RegisterAdmin(r, mw, &AdminHandler{DB: sqlDB, Tmpl: tmpl, Notifications: store, Lidarr: lidarrSvc})
	cookie := authedCookie(t, sqlDB, user)

	// Generate key: response includes the newly minted key once.
	req := httptest.NewRequest(http.MethodPost, "/admin/lidarr/integration-key", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST generate = %d, want 200", rec.Code)
	}
	generated := lidarrSvc.GetIntegrationKey()
	if len(generated) != 64 {
		t.Fatalf("generated key len = %d, want 64 hex chars", len(generated))
	}
	if !strings.Contains(rec.Body.String(), generated) {
		t.Fatalf("expected generated key shown once in response")
	}

	// Persisted encrypted in DB and retrievable on reload.
	stored, ok, err := db.GetAdminConfig(sqlDB, configKeyLidarrIntegrationKey)
	if err != nil || !ok || stored != generated {
		t.Fatalf("GetAdminConfig = (%q, %v, %v), want %q", stored, ok, err, generated)
	}

	// Subsequent GET /admin/lidarr must NOT echo the saved secret back to the browser.
	req = httptest.NewRequest(http.MethodGet, "/admin/lidarr", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/lidarr = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), generated) {
		t.Fatalf("GET /admin/lidarr leaked saved integration key in HTML")
	}

	// Revoke clears key in service and DB.
	req = httptest.NewRequest(http.MethodPost, "/admin/lidarr/integration-key", strings.NewReader("clear=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST revoke = %d, want 200", rec.Code)
	}
	if got := lidarrSvc.GetIntegrationKey(); got != "" {
		t.Fatalf("key after revoke = %q, want empty", got)
	}
}
