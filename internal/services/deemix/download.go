// download.go is QueueDownload's actual work: resolving a track's (or every
// track in an album's) download URL, streaming and decrypting it, tagging
// it, and writing it to disk - replacing what used to be a separate
// deemix-server process's job. deemix.go keeps the public Service API and
// the queue-state bookkeeping these goroutines report progress into.
package deemix

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/drevilish/playlist-lab/internal/logging"
)

// formatForBitrate maps a Settings.MaxBitrate value to the format string
// Deezer's get_url API expects.
func formatForBitrate(bitrate string) string {
	switch bitrate {
	case BitrateFLAC:
		return "FLAC"
	case BitrateMP3_128:
		return "MP3_128"
	default:
		return "MP3_320"
	}
}

func extForFormat(format string) string {
	if format == "FLAC" {
		return ".flac"
	}
	return ".mp3"
}

// fallbackChain lists the formats to try in order: just the preferred one,
// unless Settings.FallbackBitrate allows stepping down to a lower quality
// the account can actually stream at (e.g. a non-HiFi account requesting
// FLAC falls back to MP3_320 rather than failing outright).
func fallbackChain(preferred string, allowFallback bool) []string {
	all := []string{"FLAC", "MP3_320", "MP3_128"}
	start := 0
	for i, f := range all {
		if f == preferred {
			start = i
			break
		}
	}
	if !allowFallback {
		return []string{all[start]}
	}
	return all[start:]
}

// buildTrackMeta assembles trackMeta from a gwTrack, fetching whatever
// supplementary data (album genre/label/copyright/track+disc totals, BPM,
// lyrics) the enabled tag settings actually need - each is its own network
// call, so this only makes the ones a currently-off toggle wouldn't use
// anyway.
func (s *Service) buildTrackMeta(track gwTrack, settings Settings, album albumAssets) trackMeta {
	trackNum, _ := track.TRACK_NUMBER.Int64()
	discNum, _ := track.DISK_NUMBER.Int64()
	durationSec, _ := track.DURATION.Int64()
	explicitCode, _ := track.EXPLICIT_LYRICS.Int64()
	rank, _ := track.RANK.Int64()
	year, date := "", ""
	if len(track.PHYSICAL_RELEASE_DATE) >= 4 {
		year, date = track.PHYSICAL_RELEASE_DATE[:4], track.PHYSICAL_RELEASE_DATE
	}

	featuring := track.SNG_CONTRIBUTORS["featuring"]
	artists := []string{track.ART_NAME}
	artists = append(artists, featuring...)
	albumArtist := strings.TrimSpace(album.private.ART_NAME)
	if albumArtist == "" {
		albumArtist = track.ART_NAME
	}

	meta := trackMeta{
		Title: track.SNG_TITLE, Artists: artists, Album: track.ALB_TITLE, AlbumArtist: albumArtist,
		TrackNumber: int(trackNum), DiscNumber: int(discNum), Year: year, Date: date,
		ISRC: track.ISRC, DurationSec: int(durationSec), Explicit: explicitCode == 1,
		SourceID: track.SNG_ID.String(), InvolvedPeople: track.SNG_CONTRIBUTORS,
	}
	if composer := track.SNG_CONTRIBUTORS["composer"]; len(composer) > 0 {
		meta.Composer = strings.Join(composer, ", ")
	}
	if settings.Tags.ReplayGain && track.GAIN.String() != "" {
		meta.ReplayGain = track.GAIN.String() + " dB"
	}
	if settings.Tags.Rating {
		meta.Rating = computeRating(int(rank))
	}

	meta.Genre, meta.Barcode = album.public.Genre, album.public.Barcode
	meta.Label, meta.Copyright = album.private.LABEL_NAME, album.private.COPYRIGHT
	trackTotal, _ := album.private.NUMBER_TRACK.Int64()
	discTotal, _ := album.private.NUMBER_DISK.Int64()
	meta.TrackTotal, meta.DiscTotal = int(trackTotal), int(discTotal)
	meta.Cover, meta.CoverMIME = album.cover, album.coverMIME
	if settings.Tags.BPM {
		meta.BPM = fetchBPM(track.SNG_ID.String())
	}
	if settings.Tags.Lyrics && track.LYRICS_ID.String() != "" && track.LYRICS_ID.String() != "0" {
		if lyrics, err := s.dz.getLyrics(track.SNG_ID.String()); err == nil {
			meta.Lyrics = lyrics.LYRICS_TEXT
		}
	}

	if settings.TitleCasing != "" && settings.TitleCasing != "nothing" {
		meta.Title = applyCasing(meta.Title, settings.TitleCasing)
	}
	if settings.ArtistCasing != "" && settings.ArtistCasing != "nothing" {
		for i := range meta.Artists {
			meta.Artists[i] = applyCasing(meta.Artists[i], settings.ArtistCasing)
		}
		meta.AlbumArtist = applyCasing(meta.AlbumArtist, settings.ArtistCasing)
	}
	if settings.RemoveDuplicateArtists {
		unique := meta.Artists[:0]
		for _, artist := range meta.Artists {
			if !slices.Contains(unique, artist) {
				unique = append(unique, artist)
			}
		}
		meta.Artists = unique
	}
	meta.FormattedDate = formatDate(meta.Date, settings.DateFormat)
	if settings.RemoveAlbumVersion {
		meta.Title = removeAlbumVersionSuffix(meta.Title)
	}
	if settings.FeaturedToTitle != "" && settings.FeaturedToTitle != FeaturesNoChange {
		meta.Title, meta.Album = applyFeaturedToTitle(meta.Title, meta.Album, featuring, settings.FeaturedToTitle)
	}

	return meta
}

type albumAssets struct {
	public        publicAlbumInfo
	private       gwAlbum
	cover         []byte
	coverMIME     string
	separateCover []byte
}

// Album-level data is shared for one download job, including both artwork sizes.
func (s *Service) albumAssetsFor(settings Settings, albumTrack bool) func(gwTrack) albumAssets {
	var byAlbum sync.Map
	needPrivateAlbum := albumTrack || settings.Tags.AlbumArtist ||
		settings.CreateArtistFolder || settings.CreateAlbumFolder ||
		settings.Tags.Label || settings.Tags.Copyright ||
		settings.Tags.TrackTotal || settings.Tags.DiscTotal
	return func(track gwTrack) albumAssets {
		key := [2]string{track.ALB_ID.String(), track.ALB_PICTURE}
		load := sync.OnceValue(func() albumAssets {
			var album albumAssets
			if settings.Tags.Genre || settings.Tags.Barcode {
				album.public = fetchPublicAlbumInfo(key[0])
			}
			if key[0] != "" && needPrivateAlbum {
				if data, err := s.dz.getAlbum(key[0]); err == nil {
					album.private = *data
				} else {
					slog.Warn("[Deemix] album metadata lookup failed", "albumId", key[0], "error", err)
				}
			}
			if settings.Tags.Cover {
				raw := fetchCover(key[1], settings.EmbeddedArtworkSize)
				album.cover, album.coverMIME = processCoverImage(raw, settings.EmbeddedArtworkPNG, settings.JpegImageQuality)
				if settings.SaveArtwork && settings.LocalArtworkSize == settings.EmbeddedArtworkSize {
					album.separateCover = raw
				}
			}
			if settings.SaveArtwork && album.separateCover == nil {
				album.separateCover = fetchCover(key[1], settings.LocalArtworkSize)
			}
			return album
		})
		cached, _ := byAlbum.LoadOrStore(key, load)
		return cached.(func() albumAssets)()
	}
}

// fetchCover downloads a track/album's cover art at the given pixel size -
// Deezer serves any size via the same URL shape, so no resizing is needed
// on this end. Best-effort: a failure here shouldn't fail the whole
// download, just leave the file uncovered.
func fetchCover(md5Image string, size int) []byte {
	if md5Image == "" {
		return nil
	}
	if size <= 0 {
		size = 800
	}
	url := fmt.Sprintf("https://e-cdns-images.dzcdn.net/images/cover/%s/%dx%d-000000-80-0-0.jpg", md5Image, size, size)
	return fetchImageBytes(url)
}

// fetchImageBytes is fetchCover/fetchArtistImage's shared GET-and-read-body
// step - best-effort, nil on any failure.
func fetchImageBytes(url string) []byte {
	resp, err := metadataClient.Get(url)
	if err != nil {
		logging.Check(err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil
	}
	const maxArtworkBytes = 10 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArtworkBytes+1))
	if err != nil || len(data) > maxArtworkBytes {
		logging.Check(err)
		return nil
	}
	return data
}

// progressReader wraps a Reader, reporting cumulative bytes read after
// every chunk - decryptStream reads through it as it streams+decrypts, so
// this is the one place download progress can be observed from outside.
type progressReader struct {
	r      io.Reader
	read   int64
	err    error
	onRead func(read int64)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	p.read += int64(n)
	if err != nil && err != io.EOF {
		p.err = err
	}
	if p.onRead != nil {
		p.onRead(p.read)
	}
	return n, err
}

var downloadHTTPClient = &http.Client{Timeout: 10 * time.Minute}

// downloadAndDecrypt streams url (a Deezer BF_CBC_STRIPE-ciphered track
// URL) straight into destPath, decrypting as it goes so the whole file
// never needs to fit in memory.
func downloadAndDecrypt(ctx context.Context, url, trackID string, dst io.Writer, onProgress func(read, total int64)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", dzUserAgent)
	resp, err := downloadHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading track: status %d", resp.StatusCode)
	}

	total := resp.ContentLength
	src := &progressReader{r: resp.Body}
	if onProgress != nil {
		src.onRead = func(read int64) { onProgress(read, total) }
	}
	if err := decryptStream(dst, src, trackID); err != nil {
		return err
	}
	if src.err != nil {
		return fmt.Errorf("reading track download: %w", src.err)
	}
	if src.read == 0 || total >= 0 && src.read != total {
		return fmt.Errorf("incomplete track download: received %d bytes, expected %d", src.read, total)
	}
	return nil
}

// downloadOneTrack resolves track's download URL (falling back down the
// bitrate chain, and to track.FALLBACK's alternate release, same as
// deemix's own getPreferredBitrate/Track.checkAndRenewTrackToken combo)
// then downloads, decrypts, and tags it. Returns the final file path.
func (s *Service) downloadOneTrack(ctx context.Context, track gwTrack, bitrate string, settings Settings, albumTrack bool, loadAlbum func(gwTrack) albumAssets, onProgress func(read, total int64)) (string, error) {
	release, err := s.acquireDownloadSlot(ctx, settings.QueueConcurrency)
	if err != nil {
		return "", err
	}
	defer release()
	return s.downloadOneTrackLocked(ctx, track, bitrate, settings, albumTrack, loadAlbum, onProgress, true)
}

func (s *Service) downloadOneTrackLocked(ctx context.Context, track gwTrack, bitrate string, settings Settings, albumTrack bool, loadAlbum func(gwTrack) albumAssets, onProgress func(read, total int64), allowTokenRefresh bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	preferred := formatForBitrate(bitrate)
	chain := fallbackChain(preferred, settings.FallbackBitrate)

	var downloadURL, usedFormat string
	var lastErr error
	for _, format := range chain {
		u, err := s.dz.getTrackURL(track.TRACK_TOKEN, format)
		if errors.Is(err, errTrackTokenExpired) && allowTokenRefresh {
			if fresh, ferr := s.dz.getTrack(track.SNG_ID.String()); ferr == nil && fresh.TRACK_TOKEN != "" {
				track.TRACK_TOKEN = fresh.TRACK_TOKEN
				u, err = s.dz.getTrackURL(track.TRACK_TOKEN, format)
			}
		}
		if err == nil && u != "" {
			downloadURL, usedFormat = u, format
			break
		}
		lastErr = err
	}

	if downloadURL == "" {
		if fb := track.FALLBACK.Ptr(); fb != nil && !errors.Is(lastErr, errWrongLicense) {
			if fbID := fb.SNG_ID.String(); fbID != "" && fbID != "0" {
				if fbTrack, err := s.dz.getTrack(fbID); err == nil {
					slog.Warn("[Deemix] track unavailable, trying its fallback release", "trackId", track.SNG_ID.String(), "fallbackId", fbID)
					// Preserve original album placement & numbering when downloading as
					// part of an album so fallback tracks don't scatter into another folder.
					if albumTrack {
						fbTrack.ALB_ID = track.ALB_ID
						fbTrack.ALB_TITLE = track.ALB_TITLE
						fbTrack.ALB_PICTURE = track.ALB_PICTURE
						fbTrack.TRACK_NUMBER = track.TRACK_NUMBER
						fbTrack.DISK_NUMBER = track.DISK_NUMBER
					}
					fbTrack.FALLBACK = flexObject[gwFallbackRef]{}
					return s.downloadOneTrackLocked(ctx, *fbTrack, bitrate, settings, albumTrack, loadAlbum, onProgress, false)
				}
			}
		}
		// The legacy e-cdns-proxy URL scheme (feelingLucky) used to be tried
		// here; that host now fails TLS for every request, and swapping in
		// its URL hid get_url's real reason behind the TLS error.
		slog.Warn("[Deemix] no download URL for any format", "trackId", track.SNG_ID.String(), "formats", chain, "error", lastErr)
	}

	if downloadURL == "" {
		if lastErr == nil {
			lastErr = errNoTrackURL
		}
		return "", lastErr
	}

	album := loadAlbum(track)
	meta := s.buildTrackMeta(track, settings, album)
	dest := trackFilePath(settings, meta, extForFormat(usedFormat), albumTrack)
	if !withinDir(settings.DownloadLocation, dest) {
		return "", fmt.Errorf("refusing to write track outside download location: %s", dest)
	}
	folderMode := settings.FolderMode()
	fileMode := settings.FileMode()
	if err := mkdirAllWithMode(settings.DownloadLocation, filepath.Dir(dest), folderMode); err != nil {
		return "", fmt.Errorf("creating download directory: %w", err)
	}
	installed, err := installTrack(dest, settings.OverwriteFile, func(tmp *os.File) error {
		if err := downloadAndDecrypt(ctx, downloadURL, track.SNG_ID.String(), tmp, onProgress); err != nil {
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		if err := tagFile(tmp.Name(), usedFormat, meta, settings.Tags); err != nil {
			return fmt.Errorf("tagging track: %w", err)
		}
		if err := os.Chmod(tmp.Name(), fileMode); err != nil {
			return fmt.Errorf("setting file permissions: %w", err)
		}
		return nil
	})
	if err != nil || !installed {
		return dest, err
	}

	destDir := filepath.Dir(dest)
	if len(album.separateCover) > 0 {
		name := settings.CoverImageTemplate
		if name == "" {
			name = "cover"
		}
		if err := saveImageFile(destDir, name, album.separateCover, settings.LocalArtworkFormat, folderMode, fileMode); err != nil {
			slog.Warn("[Deemix] failed to save separate cover image file", "error", err)
		}
	}
	if settings.SaveArtworkArtist {
		if artistImg := fetchArtistImage(track.artistPictureHash(), settings.LocalArtworkSize); len(artistImg) > 0 {
			name := settings.ArtistImageTemplate
			if name == "" {
				name = "folder"
			}
			if err := saveImageFile(destDir, name, artistImg, settings.LocalArtworkFormat, folderMode, fileMode); err != nil {
				slog.Warn("[Deemix] failed to save artist image file", "error", err)
			}
		}
	}

	if settings.ExecuteCommand != "" {
		runPostDownloadCommand(settings.ExecuteCommand, dest)
	}

	return dest, nil
}

func installTrack(dest, mode string, write func(*os.File) error) (bool, error) {
	overwrite := mode == OverwriteYes
	if !overwrite {
		if existing, err := os.Stat(dest); err == nil {
			if !existing.Mode().IsRegular() {
				return false, fmt.Errorf("download destination is not a regular file: %s", dest)
			}
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	tmpPath := filepath.Join(filepath.Dir(dest), ".playlist-lab-"+rand.Text()+".part")
	tmp, err := os.OpenFile(tmpPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := write(tmp); err != nil {
		return false, err
	}
	if overwrite {
		err = os.Rename(tmp.Name(), dest)
	} else {
		err = os.Link(tmp.Name(), dest)
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		if errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOSYS) {
			if _, statErr := os.Stat(dest); statErr == nil {
				return false, nil
			}
			err = os.Rename(tmp.Name(), dest)
		}
	}
	return err == nil, err
}

func isFatalFSError(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.ENOSPC)
}

// mkdirAllWithMode creates target (and any missing parents) and explicitly
// chmods newly created directories under root so the process umask does not
// strip configured group/other write bits (e.g. 0775 / 0777).
func mkdirAllWithMode(root, target string, mode os.FileMode) error {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	var missing []string
	for cur := cleanTarget; ; cur = filepath.Dir(cur) {
		if _, err := os.Stat(cur); err == nil {
			break
		}
		missing = append(missing, cur)
		if cur == cleanRoot || cur == filepath.Dir(cur) {
			break
		}
	}
	if err := os.MkdirAll(cleanTarget, mode); err != nil {
		return err
	}
	for i := len(missing) - 1; i >= 0; i-- {
		_ = os.Chmod(missing[i], mode)
	}
	return nil
}

// runPostDownloadCommand runs Settings.ExecuteCommand (admin-only, same
// trust level as the admin panel already having systemd-restart power over
// deemix-server's old config) with the finished file's path as its one
// argument. Limit how long it can hold the download worker.
func runPostDownloadCommand(command, path string) {
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := append(parts[1:], path)
	cmd := exec.CommandContext(ctx, parts[0], args...)
	if err := cmd.Run(); err != nil {
		slog.Warn("[Deemix] post-download command failed", "component", "deemix", "command", command, "path", path, "error", err)
	}
}

// runTrackDownload is QueueDownload's background half for a single track:
// download+tag, reporting progress into the in-memory queue trackDownload
// (deemix.go) polls.
func (s *Service) runTrackDownload(uuid string, track gwTrack, bitrate string) {
	ctx, cleanup := s.registerCancel(uuid)
	defer cleanup()
	if ctx.Err() != nil {
		return
	}
	title, artist := track.SNG_TITLE, track.ART_NAME
	var path string
	report := func(status string, progress int, errMsg string) {
		item := QueueItem{Status: status, Progress: progress, Title: title, Artist: artist, Size: 1}
		if status == "completed" {
			item.Downloaded, item.Path = 1, path
		}
		if errMsg != "" {
			item.Errors = []queueError{{Message: errMsg}}
		}
		s.setQueueItem(uuid, item)
	}

	// "downloading" only once downloadOneTrack holds a slot and bytes flow
	// (onProgress below): trackDownload doesn't count queued time against
	// its timeout.
	report("inQueue", 0, "")
	defer func() {
		if r := recover(); r != nil {
			slog.Error("[Deemix] download worker panicked", "uuid", uuid, "title", title, "panic", r, "stack", string(debug.Stack()))
			report("failed", 0, fmt.Sprintf("internal error: %v", r))
		}
	}()
	settings := s.Settings()
	lastPct := -1
	path, err := s.downloadOneTrack(ctx, track, bitrate, settings, false, s.albumAssetsFor(settings, false), func(read, total int64) {
		pct := 0
		if total > 0 {
			pct = int(read * 100 / total)
		}
		if pct != lastPct {
			lastPct = pct
			report("downloading", pct, "")
		}
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return
		}
		slog.Error("[Deemix] download failed", "uuid", uuid, "title", title, "error", err)
		report("failed", 0, err.Error())
		return
	}
	report("completed", 100, "")
}

// runAlbumDownload is QueueDownload's background half for a whole album:
// every track downloads with up to Settings.QueueConcurrency running at
// once, and the queue item's Downloaded/Size track how many are done for
// trackDownload's "%d/%d tracks" progress detail.
func (s *Service) runAlbumDownload(uuid string, tracks []gwTrack, bitrate string) {
	ctx, cleanup := s.registerCancel(uuid)
	defer cleanup()
	if ctx.Err() != nil {
		return
	}
	if len(tracks) == 0 {
		s.setQueueItem(uuid, QueueItem{Status: "failed", Progress: 100, Errors: []queueError{{Message: "album has no tracks"}}})
		return
	}
	title, artist := tracks[0].ALB_TITLE, tracks[0].ART_NAME
	total := len(tracks)
	defer func() {
		if r := recover(); r != nil {
			slog.Error("[Deemix] album download worker panicked", "uuid", uuid, "title", title, "panic", r, "stack", string(debug.Stack()))
			s.setQueueItem(uuid, QueueItem{Status: "failed", Progress: 100, Title: title, Artist: artist, Size: total, Errors: []queueError{{Message: fmt.Sprintf("internal error: %v", r)}}})
		}
	}()

	var mu sync.Mutex
	var started bool // a track has a download slot; until then the album is queued
	var downloaded, failed int
	var firstErr string
	var outputDir string
	var fatalFS error
	report := func() {
		mu.Lock()
		defer mu.Unlock()
		d, f, errMsg, outDir := downloaded, failed, firstErr, outputDir
		status, progress := "downloading", 0
		if !started && d+f == 0 {
			status = "inQueue"
		}
		if total > 0 {
			progress = d * 100 / total
		}
		if d+f >= total {
			progress = 100
			switch {
			case f == total:
				status = "failed"
			case f > 0:
				status = "withErrors"
			default:
				status = "completed"
			}
		}
		item := QueueItem{
			Status: status, Progress: progress, Title: title, Artist: artist,
			Size: total, Downloaded: d, Failed: f, OutputPath: outDir,
		}
		if errMsg != "" {
			item.Errors = []queueError{{Message: errMsg}}
		}
		s.setQueueItem(uuid, item)
	}
	report()

	settings := s.Settings()
	loadAlbum := s.albumAssetsFor(settings, true)
	concurrency := settings.QueueConcurrency
	if concurrency < 1 {
		concurrency = 1
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
trackLoop:
	for _, track := range tracks {
		if ctx.Err() != nil {
			break
		}
		mu.Lock()
		aborted := fatalFS
		mu.Unlock()
		if aborted != nil {
			mu.Lock()
			failed++
			mu.Unlock()
			report()
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break trackLoop
		}
		if ctx.Err() != nil {
			<-sem
			break trackLoop
		}
		wg.Add(1)
		go func(track gwTrack) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("[Deemix] album track worker panicked", "uuid", uuid, "track", track.SNG_TITLE, "panic", r, "stack", string(debug.Stack()))
					mu.Lock()
					failed++
					if firstErr == "" {
						firstErr = fmt.Sprintf("internal error: %v", r)
					}
					mu.Unlock()
					report()
				}
			}()
			markStarted := func(int64, int64) {
				mu.Lock()
				first := !started
				started = true
				mu.Unlock()
				if first {
					report()
				}
			}
			if dest, err := s.downloadOneTrack(ctx, track, bitrate, settings, true, loadAlbum, markStarted); err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() != nil {
					return
				}
				if settings.LogErrors {
					slog.Warn("[Deemix] album track failed", "uuid", uuid, "track", track.SNG_TITLE, "error", err)
				}
				mu.Lock()
				failed++
				if firstErr == "" {
					firstErr = err.Error()
				}
				if isFatalFSError(err) && fatalFS == nil {
					fatalFS = err
				}
				mu.Unlock()
			} else {
				dir := filepath.Dir(dest)
				if discNum, _ := track.DISK_NUMBER.Int64(); settings.CreateCDFolder && discNum > 1 {
					dir = filepath.Dir(dir)
				}
				mu.Lock()
				downloaded++
				if outputDir == "" && withinDir(settings.DownloadLocation, dir) {
					outputDir = dir
				}
				mu.Unlock()
			}
			report()
		}(track)
	}
	wg.Wait()
}
