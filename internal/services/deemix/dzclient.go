// dzclient.go talks to Deezer directly: the GW ("gw-light.php" private
// API) + public API clients, modelled on deezer-js, and deemix's own
// get_track_url call against media.deezer.com - only the pieces this app
// uses (see deemix.go's package doc). No separate deemix-server process.
package deemix

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/logging"
)

// dzUserAgent matches deezer-js's own default - Deezer's gateway is known to
// behave differently (or reject requests outright) for unrecognized UAs.
const dzUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/79.0.3945.130 Safari/537.36"

var metadataClient = &http.Client{Timeout: 10 * time.Second}

func scrubURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

var (
	errNotLoggedIn       = errors.New("not logged in to deezer")
	errWrongLicense      = errors.New("this deezer account's plan can't stream at the requested quality")
	errGeolocation       = errors.New("this deezer account can't stream from its current country")
	errNoTrackURL        = errors.New("deezer returned no download url for this track")
	errTrackTokenExpired = errors.New("deezer track token expired")
)

// flexObject decodes a JSON object that PHP's json_encode occasionally emits
// as an empty array ([]) or null when unset.
type flexObject[T any] struct {
	val *T
}

func (f *flexObject[T]) Ptr() *T { return f.val }

func (f *flexObject[T]) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] == '[' {
		f.val = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	f.val = &v
	return nil
}

// flexString decodes a JSON string or bare JSON number (e.g. Deezer's GAIN
// field, which is usually "-8.5" but occasionally arrives as -8.5 or 0).
type flexString string

func (s flexString) String() string { return string(s) }

func (s *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		*s = flexString(str)
		return nil
	}
	*s = flexString(trimmed)
	return nil
}

var (
	publicAPIRateMu sync.Mutex
	publicAPILastAt time.Time
)

// publicAPIGet fetches a Deezer public API endpoint (api.deezer.com) with
// gentle rate limiting (~8 req/s) and retries on HTTP 429/5xx as well as
// Deezer's HTTP-200 {"error":{"code":4,"message":"Quota limit exceeded"}}.
func publicAPIGet(endpoint string, out any) error {
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		publicAPIRateMu.Lock()
		const minGap = 125 * time.Millisecond
		if wait := minGap - time.Since(publicAPILastAt); wait > 0 {
			time.Sleep(wait)
		}
		publicAPILastAt = time.Now()
		publicAPIRateMu.Unlock()

		resp, err := metadataClient.Get(endpoint)
		if err != nil {
			if attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
				continue
			}
			return err
		}
		var raw bytes.Buffer
		_, readErr := raw.ReadFrom(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		if readErr != nil {
			if attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
				continue
			}
			return readErr
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			if attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
				continue
			}
			return fmt.Errorf("deezer public API status %d", resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("deezer public API status %d", resp.StatusCode)
		}

		var apiErr struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw.Bytes(), &apiErr) == nil && apiErr.Error != nil && apiErr.Error.Code != 0 {
			if apiErr.Error.Code == 4 && attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
				continue
			}
			return fmt.Errorf("deezer API error %d: %s", apiErr.Error.Code, apiErr.Error.Message)
		}
		return json.Unmarshal(raw.Bytes(), out)
	}
	return fmt.Errorf("deezer public API request failed after retries")
}

// dzUser is the subset of deezer.getUserData's response this client needs -
// mirrors deezer-js's Deezer.current_user.
type dzUser struct {
	licenseToken      string
	canStreamHQ       bool
	canStreamLossless bool
}

// gwError is a GW API error response (result_json.error), preserved so
// callers can recognize the "invalid token" case that warrants a retry.
type gwError struct {
	raw string
}

func (e *gwError) Error() string { return "deezer gw error: " + e.raw }

func (e *gwError) isInvalidToken() bool {
	return strings.Contains(e.raw, "invalid api token") || strings.Contains(e.raw, "Invalid CSRF token")
}

// dzClient is a minimal, direct Deezer API client: ARL-cookie login against
// the private "gw-light" API (for track/album metadata and get_url license
// tokens) plus the public api.deezer.com API (for search, which needs no
// auth). One instance is shared for the whole app, matching deemix.go's
// existing one-shared-session model.
type dzClient struct {
	http *http.Client
	arl  string

	// gwLightURL, mediaURL, and publicAPIURL override Deezer's real URLs -
	// test seams only, left empty ("use the real endpoint") in production.
	gwLightURL   string
	mediaURL     string
	publicAPIURL string

	loginMu  sync.Mutex
	mu       sync.Mutex
	apiToken string // gw "checkForm" CSRF token
	user     dzUser
}

func newDZClient(arl string) *dzClient {
	c := &dzClient{}
	c.setARL(arl)
	return c
}

// setARL updates the ARL this client logs in with. The arl cookie itself is
// sent as an explicit header on every gw request (see rawGWCall), not
// seeded into the jar - the jar's only job is capturing and replaying
// whatever session cookie (sid) Deezer's server sets back on login, which
// http.Client does automatically (it appends jar cookies onto whatever
// Cookie header a request already carries, rather than replacing it) as
// long as every request actually goes through this client.
func (c *dzClient) setARL(arl string) {
	jar, _ := cookiejar.New(nil)
	c.mu.Lock()
	c.http = &http.Client{Timeout: 30 * time.Second, Jar: jar}
	c.arl = arl
	c.apiToken = ""
	c.user = dzUser{}
	c.mu.Unlock()
}

func (c *dzClient) currentARL() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.arl
}

// capabilities ensures a logged-in GW session and reports whether the account
// can stream HQ (MP3 320) and lossless (FLAC).
func (c *dzClient) capabilities() (canHQ, canLossless bool, err error) {
	if err := c.login(); err != nil {
		return false, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.user.canStreamHQ, c.user.canStreamLossless, nil
}

type gwExplicitContent struct {
	ExplicitLyrics int `json:"EXPLICIT_LYRICS_STATUS"`
	ExplicitCover  int `json:"EXPLICIT_COVER_STATUS"`
}

type gwAlbumSearchHit struct {
	ALB_ID                json.Number                   `json:"ALB_ID"`
	ALB_TITLE             string                        `json:"ALB_TITLE"`
	ALB_PICTURE           string                        `json:"ALB_PICTURE"`
	ART_ID                json.Number                   `json:"ART_ID"`
	ART_NAME              string                        `json:"ART_NAME"`
	NUMBER_TRACK          json.Number                   `json:"NUMBER_TRACK"`
	DURATION              json.Number                   `json:"DURATION"`
	PHYSICAL_RELEASE_DATE string                        `json:"PHYSICAL_RELEASE_DATE"`
	DIGITAL_RELEASE_DATE  string                        `json:"DIGITAL_RELEASE_DATE"`
	TYPE                  flexString                    `json:"TYPE"`
	EXPLICIT_ALBUM        flexObject[gwExplicitContent] `json:"EXPLICIT_ALBUM_CONTENT"`
}

func (c *dzClient) searchAlbumsGW(term string, start, nb int) ([]gwAlbumSearchHit, int, error) {
	raw, err := c.gwCall("search.music", map[string]any{
		"query":  term,
		"filter": "ALL",
		"output": "ALBUM",
		"start":  start,
		"nb":     nb,
	})
	if err != nil {
		return nil, 0, err
	}
	var res struct {
		Data  []gwAlbumSearchHit `json:"data"`
		Total int                `json:"total"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, 0, fmt.Errorf("parsing gw album search: %w", err)
	}
	return res.Data, res.Total, nil
}

// login establishes a fresh gw session: the ARL cookie identifies the
// account, deezer.getUserData both confirms it's valid and hands back the
// CSRF token every other gw call needs plus the license/streaming-quality
// flags get_track_url needs later.
type gwUserOptions struct {
	LicenseToken   string `json:"license_token"`
	WebHQ          bool   `json:"web_hq"`
	MobileHQ       bool   `json:"mobile_hq"`
	WebLossless    bool   `json:"web_lossless"`
	MobileLossless bool   `json:"mobile_lossless"`
}

func (c *dzClient) login() error {
	return c.loginIfStale("")
}

func (c *dzClient) loginIfStale(staleToken string) error {
	c.loginMu.Lock()
	defer c.loginMu.Unlock()

	c.mu.Lock()
	curToken, curLic := c.apiToken, c.user.licenseToken
	c.mu.Unlock()
	if curToken != "" && curLic != "" && curToken != staleToken {
		return nil
	}

	arl := c.currentARL()
	if arl == "" {
		return fmt.Errorf("Deemix ARL is not configured - set DEEMIX_ARL")
	}
	raw, err := c.rawGWCall("deezer.getUserData", nil, "null")
	if err != nil {
		return err
	}
	var data struct {
		CheckForm string `json:"checkForm"`
		USER      struct {
			USER_ID json.Number               `json:"USER_ID"`
			OPTIONS flexObject[gwUserOptions] `json:"OPTIONS"`
		} `json:"USER"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return fmt.Errorf("parsing deezer user data: %w", err)
	}
	if data.USER.USER_ID == "" || data.USER.USER_ID == "0" {
		return fmt.Errorf("deemix rejected DEEMIX_ARL - it may have expired, get a fresh one from your Deezer account")
	}
	var opts gwUserOptions
	if p := data.USER.OPTIONS.Ptr(); p != nil {
		opts = *p
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.arl != arl {
		return fmt.Errorf("Deezer credential changed during login, please retry")
	}
	c.apiToken = data.CheckForm
	c.user = dzUser{
		licenseToken:      opts.LicenseToken,
		canStreamHQ:       opts.WebHQ || opts.MobileHQ,
		canStreamLossless: opts.WebLossless || opts.MobileLossless,
	}
	return nil
}

// gwCall runs one gw-light API method, logging in first if this is the
// first call and retrying once (after a fresh login) if the token gw
// rejects turns out to be stale - mirrors deezer-js gw.js's api_call.
func (c *dzClient) gwCall(method string, args map[string]any) (json.RawMessage, error) {
	c.mu.Lock()
	token := c.apiToken
	c.mu.Unlock()
	if token == "" {
		if err := c.loginIfStale(""); err != nil {
			return nil, err
		}
		c.mu.Lock()
		token = c.apiToken
		c.mu.Unlock()
	}

	raw, err := c.rawGWCall(method, args, token)
	var gwErr *gwError
	if errors.As(err, &gwErr) && gwErr.isInvalidToken() {
		if lerr := c.loginIfStale(token); lerr != nil {
			return nil, lerr
		}
		c.mu.Lock()
		token = c.apiToken
		c.mu.Unlock()
		return c.rawGWCall(method, args, token)
	}
	return raw, err
}

func (c *dzClient) rawGWCall(method string, args map[string]any, token string) (json.RawMessage, error) {
	body := []byte("{}")
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		body = b
	}

	q := url.Values{
		"api_version": {"1.0"},
		"api_token":   {token},
		"input":       {"3"},
		"method":      {method},
	}
	endpoint := c.gwLightURL
	if endpoint == "" {
		endpoint = "https://www.deezer.com/ajax/gw-light.php"
	}
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequest(http.MethodPost, endpoint+"?"+q.Encode(), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", dzUserAgent)
		c.mu.Lock()
		arl, client := c.arl, c.http
		c.mu.Unlock()
		req.Header.Set("Cookie", "arl="+arl)

		resp, err := client.Do(req)
		if err != nil {
			if attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
				continue
			}
			return nil, scrubURLError(err)
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			resp.Body.Close()
			if attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
				continue
			}
			return nil, fmt.Errorf("deezer gw %s: status %d", method, resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("deezer gw %s: status %d", method, resp.StatusCode)
		}

		var data struct {
			Error   json.RawMessage `json:"error"`
			Results json.RawMessage `json:"results"`
		}
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&data)
		resp.Body.Close()
		if decErr != nil {
			return nil, fmt.Errorf("decoding gw response for %s: %w", method, decErr)
		}
		if errStr := string(bytes.TrimSpace(data.Error)); errStr != "" && errStr != "{}" && errStr != "[]" && errStr != "null" {
			return nil, &gwError{raw: errStr}
		}
		return data.Results, nil
	}
	return nil, fmt.Errorf("deezer gw %s failed after retries", method)
}

// gwTrack is song.getData's response shape, trimmed to the fields the
// download pipeline and tagger actually use. Field names/shapes below are
// verified against the real API (see this package's git history for the
// live calls used to confirm them), not just the old JS source - a couple
// (SNG_CONTRIBUTORS's role keys, GAIN as a string) differ subtly from what
// deemix's own JS types implied.
type gwTrack struct {
	SNG_ID                json.Number `json:"SNG_ID"`
	SNG_TITLE             string      `json:"SNG_TITLE"`
	DURATION              json.Number `json:"DURATION"`
	ALB_ID                json.Number `json:"ALB_ID"`
	ALB_TITLE             string      `json:"ALB_TITLE"`
	ALB_PICTURE           string      `json:"ALB_PICTURE"`
	ART_ID                json.Number `json:"ART_ID"`
	ART_NAME              string      `json:"ART_NAME"`
	TRACK_TOKEN           string      `json:"TRACK_TOKEN"`
	TRACK_NUMBER          json.Number `json:"TRACK_NUMBER"`
	DISK_NUMBER           json.Number `json:"DISK_NUMBER"`
	PHYSICAL_RELEASE_DATE string      `json:"PHYSICAL_RELEASE_DATE"`
	EXPLICIT_LYRICS       json.Number `json:"EXPLICIT_LYRICS"`
	ISRC                  string      `json:"ISRC"`
	GAIN                  flexString  `json:"GAIN"`
	RANK                  json.Number `json:"RANK"`
	LYRICS_ID             json.Number `json:"LYRICS_ID"`
	// SNG_CONTRIBUTORS is role -> credited names, e.g.
	// {"main_artist":["Daft Punk"],"author":["..."],"composer":["..."]}.
	// Known roles (mirroring deemix's own tagger.js): main_artist,
	// featuring, composer, author, engineer, mixer, producer, writer,
	// musicpublisher. Uses gwContributors because Deezer's PHP gateway emits
	// an empty JSON array ([]) instead of {} when no contributors are set.
	SNG_CONTRIBUTORS gwContributors `json:"SNG_CONTRIBUTORS"`
	// ARTISTS carries the main artist's own picture hash (ART_PICTURE) -
	// reading it here avoids a separate artist lookup just to save an
	// artist image file.
	ARTISTS []struct {
		ART_ID      json.Number `json:"ART_ID"`
		ART_PICTURE string      `json:"ART_PICTURE"`
	} `json:"ARTISTS"`
	FALLBACK flexObject[gwFallbackRef] `json:"FALLBACK"`
}

type gwFallbackRef struct {
	SNG_ID json.Number `json:"SNG_ID"`
}

// gwContributors decodes Deezer's SNG_CONTRIBUTORS field, which is normally a
// role -> names object ({"main_artist":["..."]}) but arrives as an empty JSON
// array ([]) or null when a track has no credited contributors (PHP
// json_encode([]) quirk).
type gwContributors map[string][]string

func (c *gwContributors) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] == '[' {
		*c = nil
		return nil
	}
	var m map[string][]string
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return err
	}
	*c = m
	return nil
}

// artistPictureHash returns the main artist's cover-image hash (for
// e-cdns-images.dzcdn.net/images/artist/<hash>/...) if song.getData
// included it, else "".
func (t gwTrack) artistPictureHash() string {
	for _, a := range t.ARTISTS {
		if a.ART_ID.String() == t.ART_ID.String() {
			return a.ART_PICTURE
		}
	}
	if len(t.ARTISTS) > 0 {
		return t.ARTISTS[0].ART_PICTURE
	}
	return ""
}

// gwAlbum is album.getData's response shape, trimmed similarly - only
// fetched as a supplementary lookup when a tag setting actually needs one
// of these fields (see download.go's downloadOneTrack).
//
// Deliberately NOT including GENRE_ID: gw's private API uses its own
// internal genre id space, disjoint from the public api.deezer.com genre
// ids - resolving it via fetchGenreName (which hits the public /genre/{id}
// endpoint) silently returns a real but wrong genre for almost every
// album (verified live: this album's gw GENRE_ID=27 round-tripped to "Thai
// Country" instead of the correct "Electro"). Genre name comes from
// fetchPublicAlbumGenre instead, which reads the public album endpoint's
// own already-resolved genres.data[].name.
type gwAlbum struct {
	ART_NAME     string      `json:"ART_NAME"`
	LABEL_NAME   string      `json:"LABEL_NAME"`
	COPYRIGHT    string      `json:"COPYRIGHT"`
	NUMBER_TRACK json.Number `json:"NUMBER_TRACK"`
	NUMBER_DISK  json.Number `json:"NUMBER_DISK"`
}

func (c *dzClient) getAlbum(albID string) (*gwAlbum, error) {
	raw, err := c.gwCall("album.getData", map[string]any{"ALB_ID": albID})
	if err != nil {
		return nil, err
	}
	var a gwAlbum
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("parsing album data: %w", err)
	}
	return &a, nil
}

// publicAlbumInfo is the subset of Deezer's public (unauthenticated) album
// endpoint this package reads - genre name and barcode, neither of which
// gw's own album.getData carries in a directly usable form (see gwAlbum's
// doc comment for the GENRE_ID pitfall specifically).
type publicAlbumInfo struct {
	Genre   string
	Barcode string
}

type gwPublicGenres struct {
	Data []struct {
		Name string `json:"name"`
	} `json:"data"`
}

func fetchPublicAlbumInfo(albID string) publicAlbumInfo {
	var info publicAlbumInfo
	var data struct {
		UPC    string                     `json:"upc"`
		Genres flexObject[gwPublicGenres] `json:"genres"`
	}
	if err := publicAPIGet("https://api.deezer.com/album/"+albID, &data); err != nil {
		logging.Check(err)
		return info
	}
	info.Barcode = data.UPC
	if g := data.Genres.Ptr(); g != nil && len(g.Data) > 0 {
		info.Genre = g.Data[0].Name
	}
	return info
}

// gwLyrics is song.getLyrics's response shape.
type gwLyrics struct {
	LYRICS_TEXT string `json:"LYRICS_TEXT"`
}

func (c *dzClient) getLyrics(sngID string) (*gwLyrics, error) {
	raw, err := c.gwCall("song.getLyrics", map[string]any{"SNG_ID": sngID})
	if err != nil {
		return nil, err
	}
	var l gwLyrics
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, fmt.Errorf("parsing lyrics: %w", err)
	}
	return &l, nil
}

// fetchBPM reads a track's detected BPM from Deezer's public API - gw's
// song.getData doesn't carry it, only the public api.deezer.com one does.
// Many tracks report 0 (undetected); callers should treat that as "no BPM"
// rather than a real value.
func fetchBPM(sngID string) int {
	var data struct {
		BPM float64 `json:"bpm"`
	}
	if err := publicAPIGet("https://api.deezer.com/track/"+sngID, &data); err != nil {
		logging.Check(err)
		return 0
	}
	return int(data.BPM)
}

func (c *dzClient) getTrack(sngID string) (*gwTrack, error) {
	raw, err := c.gwCall("song.getData", map[string]any{"SNG_ID": sngID})
	if err != nil {
		return nil, err
	}
	var t gwTrack
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("parsing track data: %w", err)
	}
	return &t, nil
}

func (c *dzClient) getAlbumTracks(albID string) ([]gwTrack, error) {
	raw, err := c.gwCall("song.getListByAlbum", map[string]any{"ALB_ID": albID, "nb": -1})
	if err != nil {
		return nil, err
	}
	var data struct {
		Data []gwTrack `json:"data"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("parsing album tracks: %w", err)
	}
	return data.Data, nil
}

// getTrackURL asks media.deezer.com for a signed, time-limited download URL
// for one track at the given format ("FLAC"|"MP3_320"|"MP3_128"), encrypted
// with the BF_CBC_STRIPE cipher decryptStream expects. Mirrors deezer-js
// index.js's get_tracks_url.
func (c *dzClient) getTrackURL(trackToken, format string) (string, error) {
	return c.getTrackURLOnce(trackToken, format, true)
}

func (c *dzClient) getTrackURLOnce(trackToken, format string, allowRelogin bool) (string, error) {
	c.mu.Lock()
	user, client, apiToken := c.user, c.http, c.apiToken
	c.mu.Unlock()
	if user.licenseToken == "" {
		if err := c.loginIfStale(""); err != nil {
			// Keep the cause: a network failure is not an expired ARL.
			return "", fmt.Errorf("%w: %v", errNotLoggedIn, err)
		}
		c.mu.Lock()
		user, client, apiToken = c.user, c.http, c.apiToken
		c.mu.Unlock()
		if user.licenseToken == "" {
			return "", errNotLoggedIn
		}
	}
	if (format == "FLAC" && !user.canStreamLossless) || (format == "MP3_320" && !user.canStreamHQ) {
		return "", errWrongLicense
	}

	payload := map[string]any{
		"license_token": user.licenseToken,
		"media": []map[string]any{{
			"type":    "FULL",
			"formats": []map[string]string{{"cipher": "BF_CBC_STRIPE", "format": format}},
		}},
		"track_tokens": []string{trackToken},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint := c.mediaURL
	if endpoint == "" {
		endpoint = "https://media.deezer.com/v1/get_url"
	}

	var out struct {
		Data []struct {
			Errors []struct {
				Code int `json:"code"`
			} `json:"errors"`
			Media []struct {
				Sources []struct {
					URL string `json:"url"`
				} `json:"sources"`
			} `json:"media"`
		} `json:"data"`
	}
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", dzUserAgent)

		resp, err := client.Do(req)
		if err != nil {
			if attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
				continue
			}
			return "", scrubURLError(err)
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			resp.Body.Close()
			if attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
				continue
			}
			return "", fmt.Errorf("deezer get_url: status %d", resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return "", fmt.Errorf("deezer get_url: status %d", resp.StatusCode)
		}
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&out)
		resp.Body.Close()
		if decErr != nil {
			return "", fmt.Errorf("decoding get_url response: %w", decErr)
		}
		break
	}
	if len(out.Data) == 0 {
		return "", errNoTrackURL
	}
	d := out.Data[0]
	if len(d.Errors) > 0 {
		switch d.Errors[0].Code {
		case 2000:
			return "", errTrackTokenExpired
		case 2001, 1000, 1001:
			if allowRelogin {
				if err := c.loginIfStale(apiToken); err == nil {
					return c.getTrackURLOnce(trackToken, format, false)
				}
			}
			return "", fmt.Errorf("deezer get_url error code %d", d.Errors[0].Code)
		case 2002:
			return "", errGeolocation
		default:
			return "", fmt.Errorf("deezer get_url error code %d", d.Errors[0].Code)
		}
	}
	if len(d.Media) == 0 || len(d.Media[0].Sources) == 0 {
		return "", errNoTrackURL
	}
	return d.Media[0].Sources[0].URL, nil
}
