package handlers

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/services/notifications"
)

func TestDynamicCollectionsDelete_OwnershipAndPlexSweep(t *testing.T) {
	sqlDB := newTestDB(t)
	owner := newTestUser(t, sqlDB)
	other, err := db.CreateLoginUser(sqlDB, "plex-other", "other", "tok-other", "")
	if err != nil {
		t.Fatalf("CreateLoginUser: %v", err)
	}
	if _, err := sqlDB.Exec("UPDATE users SET is_enabled = 1 WHERE id = ?", other.ID); err != nil {
		t.Fatalf("enable other user: %v", err)
	}

	var deletedPlexIDs []string
	srv := newFakePlexServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletedPlexIDs = append(deletedPlexIDs, r.URL.Path)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
	})
	serverRow, err := db.AddUserServer(sqlDB, owner.ID, "My Server", "cid-1", srv.URL, "1", "Movies", "", true)
	if err != nil {
		t.Fatalf("AddUserServer: %v", err)
	}

	dyn, err := db.CreateDynamicCollection(sqlDB, owner.ID, serverRow.ID, "1", "movie", "By Decade", "decade", "<<key_name>>s", "", "", "sync")
	if err != nil {
		t.Fatalf("CreateDynamicCollection: %v", err)
	}
	coll, err := db.CreateCollection(sqlDB, owner.ID, serverRow.ID, "1", "movie", "1990s", "", "smart", "{}", "", "sync")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	if err := db.UpdateCollectionPlexID(sqlDB, coll.ID, "plex-coll-90"); err != nil {
		t.Fatalf("UpdateCollectionPlexID: %v", err)
	}
	if _, err := sqlDB.Exec("UPDATE collections SET dynamic_set_id = ?, dynamic_key = '1990' WHERE id = ?", dyn.ID, coll.ID); err != nil {
		t.Fatalf("link collection to dynamic set: %v", err)
	}

	h := &DynamicCollectionsHandler{
		DB:            sqlDB,
		PlexAuth:      &auth.PlexClient{ClientID: "cid"},
		Tmpl:          nopTemplates(),
		Notifications: notifications.NewStore(),
	}
	router := testRouter(sqlDB, http.MethodDelete, "/dynamic-collections/{id}", h.delete)
	path := fmt.Sprintf("/dynamic-collections/%d?deleteInPlex=true", dyn.ID)

	// Another user cannot delete owner's dynamic collection set.
	rec := authedRequest(t, sqlDB, router, other, http.MethodDelete, path, "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other user delete status = %d, want 404", rec.Code)
	}
	if len(deletedPlexIDs) != 0 {
		t.Fatalf("other user triggered Plex delete: %v", deletedPlexIDs)
	}

	// Owner deleting with deleteInPlex=true sweeps the generated Plex collection and cascades DB rows.
	rec = authedRequest(t, sqlDB, router, owner, http.MethodDelete, path, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner delete status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if len(deletedPlexIDs) != 1 || deletedPlexIDs[0] != "/library/collections/plex-coll-90" {
		t.Fatalf("deletedPlexIDs = %v, want [/library/collections/plex-coll-90]", deletedPlexIDs)
	}
}
