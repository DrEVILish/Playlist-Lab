package deemix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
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
	if err := saveImageFile(destDir, "../../escape", []byte("fake-image"), "jpg", 0o755, 0o644); err != nil {
		t.Fatalf("saveImageFile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, "escape.jpg")); err == nil {
		t.Fatalf("saveImageFile wrote outside destDir")
	}
}

func TestPermissionsAndMkdirAllWithMode(t *testing.T) {
	if got := NormalizeOctalMode("775", "0755"); got != "0775" {
		t.Fatalf("NormalizeOctalMode(775) = %q, want 0775", got)
	}
	if got := NormalizeOctalMode("invalid", "0644"); got != "0644" {
		t.Fatalf("NormalizeOctalMode(invalid) = %q, want 0644", got)
	}
	root := t.TempDir()
	nested := filepath.Join(root, "Artist", "Album")
	if err := mkdirAllWithMode(root, nested, 0o775); err != nil {
		t.Fatalf("mkdirAllWithMode: %v", err)
	}
	info, err := os.Stat(nested)
	if err != nil {
		t.Fatalf("stat nested: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o775 {
		t.Fatalf("nested perm = %04o, want 0775", got)
	}
}

func TestSanitizeNameClampsUTF8LengthTo240Bytes(t *testing.T) {
	// 100 CJK runes = 300 UTF-8 bytes; must truncate cleanly on a rune boundary <= 240 bytes.
	longCJK := strings.Repeat("音", 100)
	got := sanitizeName(longCJK, "_")
	if len(got) > 240 || len(got) == 0 {
		t.Fatalf("len(got) = %d, want 1..240", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated string is not valid UTF-8: %q", got)
	}
}
