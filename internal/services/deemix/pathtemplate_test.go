package deemix

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSanitizeNameBlocksDotTraversal(t *testing.T) {
	if got := sanitizeName("..", "_"); got == ".." {
		t.Fatalf("sanitizeName(\"..\") returned %q, must not allow parent traversal", got)
	}
	if got := sanitizeName(".", "_"); got == "." {
		t.Fatalf("sanitizeName(\".\") returned %q", got)
	}
	if got := sanitizeName("a/b", "../"); got == "a../b" {
		t.Fatalf("sanitizeName allowed path separators in replacement: %q", got)
	}
}

func TestTrackFilePathStaysInsideDownloadLocation(t *testing.T) {
	base := t.TempDir()
	settings := DefaultSettings()
	settings.DownloadLocation = base
	settings.CreateArtistFolder = true
	settings.CreateAlbumFolder = true

	dest := trackFilePath(settings, trackMeta{
		Title:       "..",
		AlbumArtist: "..",
		Album:       "..",
		Artists:     []string{".."},
		SourceID:    "42",
	}, ".mp3", true)

	if !withinDir(base, dest) {
		t.Fatalf("trackFilePath escaped DownloadLocation: base=%q dest=%q", base, dest)
	}
}

func TestSaveImageFileStaysInsideDir(t *testing.T) {
	parent := t.TempDir()
	destDir := filepath.Join(parent, "album")
	if err := saveImageFile(destDir, "../../escape", []byte("fake-image"), "jpg"); err != nil {
		t.Fatalf("saveImageFile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, "escape.jpg")); err == nil {
		t.Fatalf("saveImageFile wrote outside destDir")
	}
}
