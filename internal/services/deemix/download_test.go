package deemix

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDownloadRejectsEmptyOrTruncatedTrack(t *testing.T) {
	for _, tc := range []struct {
		name, length, body string
		wantError          bool
	}{
		{name: "empty", length: "0", wantError: true},
		{name: "short response", length: "2048", body: "short", wantError: true},
		{name: "complete partial final block", length: "5", body: "audio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", tc.length)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			var out bytes.Buffer
			err := downloadAndDecrypt(context.Background(), server.URL, "123", &out, nil)
			if (err != nil) != tc.wantError {
				t.Fatalf("download error = %v, want error: %t", err, tc.wantError)
			}
			if !tc.wantError && out.String() != tc.body {
				t.Fatalf("downloaded %q, want %q", out.String(), tc.body)
			}
		})
	}
}

func TestInstallTrackLeavesExistingFileUnlessExplicitlyOverwriting(t *testing.T) {
	for _, mode := range []string{"", OverwriteNo, OverwriteKeepBoth, OverwriteOnlyTags, OverwriteDontCheckExt, OverwriteYes} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "track.mp3")
			if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			installed, err := installTrack(path, mode, func(file *os.File) error {
				_, err := file.WriteString("new track")
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			want := "original"
			if mode == OverwriteYes {
				want = "new track"
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != want || installed != (mode == OverwriteYes) {
				t.Fatalf("file = %q, error = %v, installed = %t, want %q", data, err, installed, want)
			}
		})
	}
}

func TestInstallTrackHandlesConcurrentWritersWithoutOverwriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "track.mp3")
	firstStarted := make(chan struct{})
	firstMayPublish := make(chan struct{})
	firstResult := make(chan error, 1)
	go func() {
		installed, err := installTrack(path, OverwriteNo, func(file *os.File) error {
			close(firstStarted)
			<-firstMayPublish
			_, err := file.WriteString("first")
			return err
		})
		if err == nil && installed {
			err = fmt.Errorf("first writer should have kept the existing file")
		}
		firstResult <- err
	}()
	<-firstStarted
	installed, err := installTrack(path, OverwriteNo, func(file *os.File) error {
		_, err := file.WriteString("second")
		return err
	})
	close(firstMayPublish)
	if err != nil || !installed {
		t.Fatalf("second write = %t, %v", installed, err)
	}
	if err := <-firstResult; err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "second" {
		t.Fatalf("file = %q, error = %v, want second", data, err)
	}
}

func TestRunAlbumDownloadRecordsErrorsAndAbortsOnFatalFS(t *testing.T) {
	svc := New(Config{ARL: "test"}, nil, nil)
	svc.settings.DownloadLocation = filepath.Join(t.TempDir(), "readonly")
	if err := os.MkdirAll(svc.settings.DownloadLocation, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(svc.settings.DownloadLocation, 0o755)

	// Album with 2 tracks; media server returns a URL so download reaches disk
	gwServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{},
			"results": map[string]any{
				"checkForm": "tok",
				"USER":      map[string]any{"USER_ID": "1", "OPTIONS": map[string]any{"license_token": "lic", "web_hq": true}},
			},
		})
	}))
	defer gwServer.Close()
	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"media": []map[string]any{{"sources": []map[string]any{{"url": "http://127.0.0.1:1/unused"}}}}}},
		})
	}))
	defer mediaServer.Close()
	svc.dz.gwLightURL = gwServer.URL
	svc.dz.mediaURL = mediaServer.URL

	tracks := []gwTrack{
		{SNG_ID: "1", SNG_TITLE: "One", ART_NAME: "Artist", ALB_TITLE: "Album", TRACK_TOKEN: "t1"},
		{SNG_ID: "2", SNG_TITLE: "Two", ART_NAME: "Artist", ALB_TITLE: "Album", TRACK_TOKEN: "t2"},
	}
	svc.runAlbumDownload("album_test_1", tracks, "3")
	item, _ := svc.GetQueueItem("album_test_1")
	if item == nil || item.Status != "failed" {
		t.Fatalf("item = %+v, want status=failed", item)
	}
	if len(item.Errors) == 0 || item.Errors[0].Message == "" {
		t.Fatalf("expected non-empty QueueItem.Errors on album failure, got %+v", item.Errors)
	}
}

func TestSweepOrphanedPartFiles(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "Artist", "Album")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	orphans := []string{
		filepath.Join(sub, ".playlist-lab-abc.part"),
		filepath.Join(sub, ".playlist-lab-abc.part.tagtmp"),
		filepath.Join(sub, ".playlist-lab-art-123"),
	}
	keep := filepath.Join(sub, "01 - Track.flac")
	for _, p := range append(orphans, keep) {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sweepOrphanedPartFiles(dir, 0)
	for _, orphan := range orphans {
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Fatalf("expected orphaned temp file %s to be removed, stat err = %v", orphan, err)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("expected real track to stay, stat err = %v", err)
	}
}

func TestCancelDownloadAndClearCompletedQueue(t *testing.T) {
	svc := New(Config{ARL: "test"}, nil, nil)

	ctx, cleanup := svc.registerCancel("active_1")
	defer cleanup()
	svc.setQueueItem("active_1", QueueItem{Title: "Song A", Status: "downloading"})
	svc.setQueueItem("queued_1", QueueItem{Title: "Song B", Status: "inQueue"})
	svc.setQueueItem("done_1", QueueItem{Title: "Song C", Status: "completed", Progress: 100})
	svc.setQueueItem("failed_1", QueueItem{Title: "Song D", Status: "failed"})

	if !svc.CancelDownload("active_1") {
		t.Fatalf("expected CancelDownload(active_1) to return true")
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("expected active_1 context to be canceled, got %v", ctx.Err())
	}
	// Late worker status updates must not overwrite cancelled.
	svc.setQueueItem("active_1", QueueItem{Title: "Song A", Status: "failed"})
	item, _ := svc.GetQueueItem("active_1")
	if item == nil || item.Status != "cancelled" {
		t.Fatalf("active_1 = %+v, want status=cancelled", item)
	}
	if svc.CancelDownload("done_1") {
		t.Fatalf("expected CancelDownload on completed item to return false")
	}
	if svc.CancelDownload("missing") {
		t.Fatalf("expected CancelDownload on unknown uuid to return false")
	}

	removed := svc.ClearCompletedQueue()
	if removed != 3 {
		t.Fatalf("ClearCompletedQueue() removed %d, want 3 (completed, failed, cancelled)", removed)
	}
	remaining := svc.ListQueue()
	if len(remaining) != 1 || remaining[0].UUID != "queued_1" {
		t.Fatalf("remaining queue = %+v, want only queued_1", remaining)
	}
}
