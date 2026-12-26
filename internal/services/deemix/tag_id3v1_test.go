package deemix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppendID3v1_OneBytePerCharacter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mp3")
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendID3v1(path, trackMeta{Title: "Beyoncé 東京", Album: strings.Repeat("é", 40)}, TagSettings{Title: true, Album: true}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tag := got[len("audio"):]
	if len(tag) != 128 {
		t.Fatalf("tag is %d bytes, want 128", len(tag))
	}
	if title := strings.TrimRight(string(tag[3:33]), "\x00"); title != "Beyonc\xe9 ??" {
		t.Errorf("title = %q", title)
	}
	if album := string(tag[63:93]); album != strings.Repeat("\xe9", 30) {
		t.Errorf("album = %q", album)
	}
}
