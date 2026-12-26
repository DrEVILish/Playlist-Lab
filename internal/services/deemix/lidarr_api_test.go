package deemix

import (
	"crypto/cipher"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/blowfish"
)

func encryptTrackForTest(t *testing.T, trackID string, plain []byte) []byte {
	t.Helper()
	key := blowfishKey(trackID)
	block, err := blowfish.NewCipher(key)
	if err != nil {
		t.Fatalf("blowfish.NewCipher: %v", err)
	}
	out := append([]byte(nil), plain...)
	for i := 0; i*2048 < len(out); i++ {
		start := i * 2048
		end := start + 2048
		if i%3 == 0 && end <= len(out) {
			mode := cipher.NewCBCEncrypter(block, blowfishIV)
			mode.CryptBlocks(out[start:end], out[start:end])
		}
	}
	return out
}

func TestQueueAlbumForLidarrAndOutputPath(t *testing.T) {
	dlDir := t.TempDir()
	// Minimal valid MP3-like bytes (>2048 bytes so one encrypted Blowfish stripe runs).
	plainAudio := make([]byte, 4096)
	copy(plainAudio, "ID3\x03\x00\x00\x00\x00\x00\x00")
	encryptedAudio := encryptTrackForTest(t, "555", plainAudio)

	var requestedFormat string
	var mediaSrv, gwSrv *httptest.Server
	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(encryptedAudio)
	}))
	defer audioSrv.Close()

	mediaSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Media []struct {
				Formats []struct {
					Format string `json:"format"`
				} `json:"formats"`
			} `json:"media"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Media) > 0 && len(body.Media[0].Formats) > 0 {
			requestedFormat = body.Media[0].Formats[0].Format
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"media":[{"sources":[{"url":"` + audioSrv.URL + `/track"}]}]}]}`))
	}))
	defer mediaSrv.Close()

	gwSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("method") {
		case "deezer.getUserData":
			_, _ = w.Write([]byte(`{"results":{"checkForm":"tok","USER":{"USER_ID":99,"OPTIONS":{"license_token":"lic","web_hq":true,"web_lossless":true}}}}`))
		case "song.getListByAlbum":
			_, _ = w.Write([]byte(`{"results":{"data":[{"SNG_ID":"555","SNG_TITLE":"One More Time","DURATION":"320","ALB_ID":"302127","ALB_TITLE":"Discovery","ART_ID":"27","ART_NAME":"Daft Punk","TRACK_TOKEN":"tt-1","TRACK_NUMBER":"1","DISK_NUMBER":"1","PHYSICAL_RELEASE_DATE":"2001-03-12","EXPLICIT_LYRICS":"0"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"results":{}}`))
		}
	}))
	defer gwSrv.Close()

	svc := New(Config{ARL: "test-arl"}, nil, nil)
	svc.dz.gwLightURL = gwSrv.URL
	svc.dz.mediaURL = mediaSrv.URL
	s := DefaultSettings()
	s.DownloadLocation = dlDir
	s.CreateArtistFolder = true
	s.ArtistNameTemplate = "%artist%"
	s.CreateAlbumFolder = true
	s.AlbumNameTemplate = "%album%"
	s.MaxBitrate = BitrateMP3_128 // default is 128; Lidarr will request MP3_320 ("3")
	s.Tags = TagSettings{}        // skip external cover/genre fetches in unit test
	s.SaveArtwork = false
	svc.settings = s

	// Also seed a non-Lidarr UI download to prove ListLidarrQueue isolates it.
	svc.setQueueItem("ui_track_1", QueueItem{UserID: 1, Status: "completed", Title: "UI Only", Progress: 100})

	status := svc.AccountStatus()
	if !status.OK || !status.CanStreamHQ || !status.CanStreamLossless || status.DownloadLocation != dlDir {
		t.Fatalf("AccountStatus = %+v", status)
	}

	queued, bitrate, err := svc.QueueAlbumForLidarr("https://www.deezer.com/album/302127", "3")
	if err != nil {
		t.Fatalf("QueueAlbumForLidarr: %v", err)
	}
	if bitrate != BitrateMP3_320 || !strings.HasPrefix(queued.UUID, "lidarr_album_302127_3/") {
		t.Fatalf("queued = %+v, bitrate = %q", queued, bitrate)
	}

	deadline := time.Now().Add(5 * time.Second)
	var doneEntry *QueueEntry
	for time.Now().Before(deadline) {
		entries := svc.ListLidarrQueue()
		if len(entries) != 1 {
			t.Fatalf("ListLidarrQueue len = %d, want 1 (UI download leaked?)", len(entries))
		}
		if entries[0].Item.Status == "completed" || entries[0].Item.Status == "failed" {
			e := entries[0]
			doneEntry = &e
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if doneEntry == nil {
		t.Fatal("timed out waiting for Lidarr album download")
	}
	if doneEntry.Item.Status != "completed" {
		t.Fatalf("download status = %q (err=%q), want completed", doneEntry.Item.Status, doneEntry.Error)
	}
	if requestedFormat != "MP3_320" {
		t.Fatalf("requestedFormat = %q, want MP3_320 (override ignored)", requestedFormat)
	}
	wantDir := filepath.Join(dlDir, "Daft Punk", "Discovery")
	if doneEntry.Item.OutputPath != wantDir {
		t.Fatalf("OutputPath = %q, want %q", doneEntry.Item.OutputPath, wantDir)
	}
	if _, err := os.Stat(filepath.Join(wantDir, "01 - One More Time.mp3")); err != nil {
		t.Fatalf("expected downloaded file in %s: %v", wantDir, err)
	}

	if !svc.RemoveLidarrDownload(queued.UUID) {
		t.Fatalf("RemoveLidarrDownload(%q) = false, want true", queued.UUID)
	}
	if entries := svc.ListLidarrQueue(); len(entries) != 0 {
		t.Fatalf("ListLidarrQueue after remove = %+v, want empty", entries)
	}
	// UI download must remain untouched.
	if ui, _ := svc.GetQueueItem("ui_track_1"); ui == nil {
		t.Fatalf("RemoveLidarrDownload unexpectedly affected non-Lidarr queue item")
	}
}

func TestSearchAlbumsCatalogGWAndRecent(t *testing.T) {
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("method") {
		case "deezer.getUserData":
			_, _ = w.Write([]byte(`{"results":{"checkForm":"tok","USER":{"USER_ID":99,"OPTIONS":{"license_token":"lic","web_hq":true,"web_lossless":true}}}}`))
		case "search.music":
			_, _ = w.Write([]byte(`{"results":{"total":1,"data":[{"ALB_ID":"302127","ALB_TITLE":"Discovery","ART_NAME":"Daft Punk","NUMBER_TRACK":"14","DURATION":"3650","DIGITAL_RELEASE_DATE":"2001-03-12","TYPE":"album","EXPLICIT_ALBUM_CONTENT":{"EXPLICIT_LYRICS_STATUS":0,"EXPLICIT_COVER_STATUS":0}}]}}`))
		default:
			_, _ = w.Write([]byte(`{"results":{}}`))
		}
	}))
	defer gwSrv.Close()

	pubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chart/0/albums":
			_, _ = w.Write([]byte(`{"total":1,"data":[{"id":123,"title":"Chart Hit","link":"https://www.deezer.com/album/123","nb_tracks":10,"record_type":"album","explicit_lyrics":true,"artist":{"name":"Artist A"}}]}`))
		case "/search/album":
			_, _ = w.Write([]byte(`{"total":1,"data":[{"id":456,"title":"Public Hit","link":"https://www.deezer.com/album/456","nb_tracks":8,"record_type":"ep","explicit_lyrics":false,"artist":{"name":"Artist B"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pubSrv.Close()

	svc := New(Config{ARL: "test-arl"}, nil, nil)
	svc.dz.gwLightURL = gwSrv.URL
	svc.dz.publicAPIURL = pubSrv.URL

	albums, total, err := svc.SearchAlbumsCatalog("Daft Punk Discovery", 0, 10)
	if err != nil || total != 1 || len(albums) != 1 {
		t.Fatalf("GW SearchAlbumsCatalog = (%+v, %d, %v)", albums, total, err)
	}
	if albums[0].ID != "302127" || albums[0].ReleaseDate != "2001-03-12" || albums[0].Duration != 3650 {
		t.Fatalf("unexpected GW album: %+v", albums[0])
	}

	recent, rTotal, err := svc.RecentAlbumsCatalog(10)
	if err != nil || rTotal != 1 || len(recent) != 1 || recent[0].ID != "123" || !recent[0].Explicit {
		t.Fatalf("RecentAlbumsCatalog = (%+v, %d, %v)", recent, rTotal, err)
	}

	// Without ARL, SearchAlbumsCatalog falls back cleanly to public API.
	svcNoARL := New(Config{}, nil, nil)
	svcNoARL.dz.publicAPIURL = pubSrv.URL
	pubAlbums, _, err := svcNoARL.SearchAlbumsCatalog("Public Hit", 0, 10)
	if err != nil || len(pubAlbums) != 1 || pubAlbums[0].ID != "456" {
		t.Fatalf("public fallback SearchAlbumsCatalog = (%+v, %v)", pubAlbums, err)
	}
}
