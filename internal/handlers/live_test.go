package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/pulse"
	"github.com/drevilish/playlist-lab/internal/services/importreview"
)

func TestStreamFragment_SendsChangesOnceThenDone(t *testing.T) {
	var sig pulse.Signal
	changes, unsubscribe := sig.Subscribe()
	defer unsubscribe()

	states := []string{"one", "one", "two\nlines", "broken", "end"}
	step := 0
	rec := httptest.NewRecorder()
	streamFragment(rec, httptest.NewRequest(http.MethodGet, "/x/stream", nil), changes, func(w http.ResponseWriter) bool {
		s := states[step]
		step++
		sig.Notify()
		if s == "broken" {
			http.Error(w, s, http.StatusInternalServerError)
			return false
		}
		io.WriteString(w, s)
		return s == "end"
	})

	want := "data: one\n\ndata: two\ndata: lines\n\ndata: end\n\nevent: done\ndata: done\n\n"
	if got := rec.Body.String(); got != want {
		t.Fatalf("stream = %q\nwant %q", got, want)
	}
}

func TestStreamFragment_StopsWhenTheBrowserLeaves(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		streamFragment(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x/stream", nil).WithContext(ctx), nil,
			func(w http.ResponseWriter) bool { io.WriteString(w, "x"); return false })
	}()
	cancel()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("stream still running after the request ended")
	}
}

func TestPreviewStream_PushesProgressThenReview(t *testing.T) {
	sqlDB := newTestDB(t)
	user := newTestUser(t, sqlDB)
	h := &ImportHandler{DB: sqlDB, Tmpl: nopTemplates(), Reviews: importreview.NewStore()}
	router := testRouter(sqlDB, http.MethodGet, "/import/preview/{sessionId}/stream", h.previewStream)

	sess := h.Reviews.NewBare("fake", "abc", user.ID)
	sess.SetProgress(importreview.Progress{Phase: "matching", Current: 1, Total: 2})
	go func() {
		time.Sleep(50 * time.Millisecond)
		sess.SetTracks([]importreview.Track{{Title: "Song One"}})
		sess.SetProgress(importreview.Progress{Phase: "review"})
	}()
	body := authedRequest(t, sqlDB, router, user, http.MethodGet, "/import/preview/"+sess.ID+"/stream", "", "").Body.String()
	progress, review := strings.Index(body, "1 / 2 tracks"), strings.Index(body, "Song One")
	if progress < 0 || review < progress || !strings.HasSuffix(body, "event: done\ndata: done\n\n") {
		t.Fatalf("want progress, review, done; got:\n%s", body)
	}

	// Another user's (or a lost) session ends at once with an explanation.
	other, err := db.CreateUser(sqlDB, "plex-other", "other", "tok", "")
	if err != nil {
		t.Fatal(err)
	}
	body = authedRequest(t, sqlDB, router, other, http.MethodGet, "/import/preview/"+sess.ID+"/stream", "", "").Body.String()
	if strings.Contains(body, "Song One") || !strings.Contains(body, "no longer available") || !strings.Contains(body, "event: done") {
		t.Fatalf("other user's stream = %s", body)
	}
}
