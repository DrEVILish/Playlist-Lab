package deemix

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/bogem/id3v2/v2"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/db/dbtest"
	"github.com/drevilish/playlist-lab/internal/services/matching"
	"github.com/drevilish/playlist-lab/internal/services/musicbrainz"
	"github.com/go-flac/flacvorbis/v2"
	flac "github.com/go-flac/go-flac/v2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTagMP3File_UsesUTF16AndUTF16LEIPLS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "track.mp3")
	// Fake MP3 audio payload (>= 10 bytes so id3v2.Open header probe succeeds cleanly).
	payload := make([]byte, 32)
	copy(payload, []byte{0xFF, 0xFB, 0x90, 0x00})
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	tags := DefaultSettings().Tags
	tags.InvolvedPeople = true
	tags.Lyrics = true
	tags.TrackTotal = true
	tags.Source = true
	meta := trackMeta{
		Title:       "Jóga",
		Artists:     []string{"Björk", "François"},
		Album:       "Homogenic",
		AlbumArtist: "Björk",
		TrackNumber: 2,
		TrackTotal:  10,
		Year:        "1997",
		Date:        "1997-09-22",
		Lyrics:      "All is full of love — Café",
		InvolvedPeople: map[string][]string{
			"producer": {"François"},
		},
		SourceID: "123",
	}
	if err := tagMP3File(path, meta, tags); err != nil {
		t.Fatalf("tagMP3File: %v", err)
	}

	tag, err := id3v2.Open(path, id3v2.Options{Parse: true})
	if err != nil {
		t.Fatalf("reopen mp3: %v", err)
	}
	defer tag.Close()

	if tag.Version() != 3 {
		t.Fatalf("ID3 version = %d, want 3", tag.Version())
	}
	for _, f := range tag.GetFrames("TXXX") {
		txxx, ok := f.(id3v2.UserDefinedTextFrame)
		if ok && txxx.Encoding.Equals(id3v2.EncodingUTF8) {
			t.Fatalf("TXXX %q unexpectedly wrote UTF-8 encoding in ID3v2.3", txxx.Description)
		}
	}
	iplsFrames := tag.GetFrames("IPLS")
	if len(iplsFrames) != 1 {
		t.Fatalf("got %d IPLS frames, want 1", len(iplsFrames))
	}
	unk, ok := iplsFrames[0].(id3v2.UnknownFrame)
	if !ok {
		t.Fatalf("IPLS frame type = %T, want UnknownFrame", iplsFrames[0])
	}
	if len(unk.Body) < 3 || unk.Body[0] != 0x01 || unk.Body[1] != 0xFF || unk.Body[2] != 0xFE {
		t.Fatalf("IPLS body prefix = %x, want UTF-16 BOM [01 ff fe ...]", unk.Body[:min(6, len(unk.Body))])
	}
	if !bytes.Contains(unk.Body, encodeUTF16LEBOM("François")) {
		t.Fatalf("IPLS body missing UTF-16LE BOM-encoded non-ASCII name François")
	}
}

func TestTagFLACFile_AtomicWriteAndNoTempLeftover(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "track.flac")
	// Minimal valid FLAC: "fLaC" + last-block STREAMINFO(type=0, len=34) + 34 zero bytes + frame bytes.
	flacHeader := []byte{'f', 'L', 'a', 'C', 0x80, 0x00, 0x00, 0x22}
	raw := append(flacHeader, make([]byte, 34)...)
	raw = append(raw, 0xFF, 0xF8)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	tags := DefaultSettings().Tags
	tags.InvolvedPeople = true
	tags.Lyrics = true
	tags.TrackTotal = true
	tags.Source = true
	if err := tagFLACFile(path, trackMeta{Title: "Æther", Artists: []string{"Sigur Rós"}}, tags); err != nil {
		t.Fatalf("tagFLACFile: %v", err)
	}

	if _, err := os.Stat(path + ".tagtmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file %q should not remain after atomic rename", path+".tagtmp")
	}

	f, err := flac.ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile after tagFLACFile: %v", err)
	}
	defer f.Close()

	var foundTitle string
	for _, m := range f.Meta {
		if m.Type == flac.VorbisComment {
			cmt, err := flacvorbis.ParseFromMetaDataBlock(*m)
			if err != nil {
				t.Fatalf("ParseFromMetaDataBlock: %v", err)
			}
			vals, _ := cmt.Get("TITLE")
			if len(vals) > 0 {
				foundTitle = vals[0]
			}
		}
	}
	if foundTitle != "Æther" {
		t.Fatalf("TITLE vorbis comment = %q, want Æther", foundTitle)
	}
}

func TestFindBestMatches_ResortsAfterMusicBrainzLivePenalty(t *testing.T) {
	sqlDB := dbtest.New(t)

	// Seed MusicBrainz SQLite cache: keys are "isrc:<UPPERCASE_ISRC>".
	if err := db.SaveMusicBrainzCache(sqlDB, "isrc:ISRC-LIVE", true, true); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMusicBrainzCache(sqlDB, "isrc:ISRC-STUDIO", false, true); err != nil {
		t.Fatal(err)
	}

	dzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/track":
			// First candidate is an exact match (100 -> 65 after -35 live penalty),
			// second scores ~85 and is studio -> must sort first after re-sorting.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": 1, "title": "Yellow", "artist": map[string]any{"name": "Coldplay"}, "album": map[string]any{"title": "Parachutes"}},
					{"id": 2, "title": "Yellow", "artist": map[string]any{"name": "Coldplay & Friends"}, "album": map[string]any{"title": "Parachutes"}},
				},
			})
		case "/track/1":
			_ = json.NewEncoder(w).Encode(map[string]any{"isrc": "ISRC-LIVE"})
		case "/track/2":
			_ = json.NewEncoder(w).Encode(map[string]any{"isrc": "ISRC-STUDIO"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer dzSrv.Close()

	origClient := metadataClient
	metadataClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		copied := req.Clone(req.Context())
		copied.URL.Scheme = "http"
		copied.URL.Host = dzSrv.Listener.Addr().String()
		return http.DefaultTransport.RoundTrip(copied)
	})}
	defer func() { metadataClient = origClient }()

	svc := New(Config{}, sqlDB, nil)
	svc.SetMusicBrainz(musicbrainz.New(sqlDB, "test"))

	got, err := svc.FindBestMatches("Yellow", "Coldplay", matching.Settings{MinMatchScore: 50}, 2)
	if err != nil {
		t.Fatalf("FindBestMatches: %v", err)
	}
	if len(got) == 0 || got[0].Match.ID != 2 {
		t.Fatalf("expected studio candidate ID=2 to sort first after live penalty, got %+v", got)
	}
}
