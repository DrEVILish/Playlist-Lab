// artwork.go covers Settings' image-handling knobs beyond the plain
// embedded cover already wired in download.go: converting the embedded
// cover to PNG / a specific JPEG quality, and saving separate cover/artist
// image files alongside a download. Both formats decode/encode through the
// stdlib (image/jpeg, image/png) - no new dependency needed for either.
package deemix

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"

	"github.com/drevilish/playlist-lab/internal/logging"
)

// processCoverImage re-encodes raw (a JPEG straight off Deezer's CDN) as
// PNG if asPNG is set, else as JPEG at jpegQuality (1-100). Returns the
// processed bytes and the MIME type they're actually encoded as - always
// use the returned MIME, not an assumed one, when embedding or saving it.
// Falls back to the original bytes/"image/jpeg" if decoding fails, so a
// CDN response this package can't parse doesn't kill the whole download.
func processCoverImage(raw []byte, asPNG bool, jpegQuality int) ([]byte, string) {
	if len(raw) == 0 {
		return nil, "image/jpeg"
	}
	// Deezer's CDN already returns quality-80 JPEG; skip decode+re-encode
	// unless converting to PNG or explicitly lowering JPEG quality.
	if !asPNG && (jpegQuality <= 0 || jpegQuality >= 80) {
		return raw, "image/jpeg"
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		logging.Check(err)
		return raw, "image/jpeg"
	}

	var buf bytes.Buffer
	if asPNG {
		if err := png.Encode(&buf, img); err != nil {
			logging.Check(err)
			return raw, "image/jpeg"
		}
		return buf.Bytes(), "image/png"
	}

	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: jpegQuality}); err != nil {
		logging.Check(err)
		return raw, "image/jpeg"
	}
	return buf.Bytes(), "image/jpeg"
}

// localImageExt maps Settings.LocalArtworkFormat to a file extension,
// defaulting to jpg for anything unrecognized.
func localImageExt(format string) string {
	switch format {
	case "png":
		return ".png"
	default:
		return ".jpg"
	}
}

// saveImageFile writes image bytes next to a download (dir/name.ext),
// converting to PNG first if the configured format calls for it. Failures
// are logged by the caller, not returned as fatal - a missing artwork file
// shouldn't fail the track/album download it's decorating.
func saveImageFile(dir, name string, raw []byte, format string, folderMode, fileMode os.FileMode) error {
	if len(raw) == 0 {
		return nil
	}
	ext := localImageExt(format)
	data := raw
	if ext == ".png" {
		converted, mime := processCoverImage(raw, true, 0)
		if mime == "image/png" {
			data = converted
		}
	}
	name = sanitizeName(name, "_")
	if name == "" {
		name = "cover"
	}
	dest := filepath.Join(dir, name+ext)
	if !withinDir(dir, dest) {
		return fmt.Errorf("refusing to write artwork outside download directory: %s", dest)
	}
	if err := os.MkdirAll(dir, folderMode); err != nil {
		return err
	}
	// Write atomically via a temp file so concurrent album workers never tear
	// cover.jpg / folder.jpg on disk.
	tmp, err := os.CreateTemp(dir, ".playlist-lab-art-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, fileMode); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// fetchArtistImage downloads a track's main artist image at the given
// pixel size, using the ART_PICTURE hash song.getData already returned
// (see gwTrack.artistPictureHash) - same CDN URL shape as album covers,
// just under /images/artist/ instead of /images/cover/.
func fetchArtistImage(pictureHash string, size int) []byte {
	if pictureHash == "" {
		return nil
	}
	if size <= 0 {
		size = 1200
	}
	url := fmt.Sprintf("https://e-cdns-images.dzcdn.net/images/artist/%s/%dx%d-000000-80-0-0.jpg", pictureHash, size, size)
	return fetchImageBytes(url)
}
