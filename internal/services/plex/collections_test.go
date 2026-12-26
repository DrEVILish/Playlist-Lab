package plex

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReorderCollectionDeduplicatesTargetKeys(t *testing.T) {
	moves := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{"ratingKey": "A"},
						{"ratingKey": "B"},
					},
				},
			})
			return
		}
		if r.Method == http.MethodPut {
			moves++
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "tok", "client-id", "machine-id")
	// Duplicate "A" in external list must be deduplicated so ["A", "B"] is a no-op.
	if err := client.ReorderCollection("coll-1", []string{"A", "B", "A"}); err != nil {
		t.Fatalf("ReorderCollection: %v", err)
	}
	if moves != 0 {
		t.Fatalf("expected 0 move requests for already-ordered deduplicated list, got %d", moves)
	}
}

func TestFilterLibraryPage_FallsBackToParentStudio(t *testing.T) {
	items := []Track{
		{RatingKey: "1", Title: "Song 1", ParentStudio: "Warp Records"},
		{RatingKey: "2", Title: "Song 2", Studio: "Ninja Tune"},
		{RatingKey: "3", Title: "Song 3", ParentStudio: "Sub Pop"},
	}
	got := filterLibraryPage(items, LibraryFilterOptions{Studios: []string{"warp records"}})
	if len(got) != 1 || got[0].RatingKey != "1" {
		t.Fatalf("filterLibraryPage studio fallback = %+v, want only track 1", got)
	}
}

func TestGetCollectionItems_Maps404ToErrNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "tok", "client-id", "machine-id")
	_, err := client.GetCollectionItems("deleted-coll")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetCollectionItems(404) err = %v, want ErrNotFound", err)
	}
}
