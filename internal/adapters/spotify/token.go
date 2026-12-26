// Package spotify is the Spotify integration: OAuth-backed Web API access
// plus the playlist source and cross-import target built on it.
package spotify

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/drevilish/playlist-lab/internal/crypto"
	"github.com/drevilish/playlist-lab/internal/db"
	"github.com/drevilish/playlist-lab/internal/logging"
)

var errDecryptCredentials = errors.New("failed to decrypt Spotify credentials")

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// getCredentials decrypts the user's own Spotify app Client ID/Secret.
func getCredentials(sqlDB *sql.DB, secret string, userID int64) (clientID, clientSecret string, err error) {
	creds, err := db.GetSpotifyCredentials(sqlDB, userID)
	if err != nil {
		return "", "", err
	}
	if creds == nil {
		return "", "", errors.New("Spotify credentials not configured. Please provide your Client ID and Client Secret in Settings")
	}
	clientID, err = crypto.Decrypt(creds.ClientID, secret)
	if err != nil {
		return "", "", fmt.Errorf("%w (client ID): %v", errDecryptCredentials, err)
	}
	clientSecret, err = crypto.Decrypt(creds.ClientSecret, secret)
	if err != nil {
		return "", "", fmt.Errorf("%w (client secret): %v", errDecryptCredentials, err)
	}
	return clientID, clientSecret, nil
}

// refreshLocks serializes GetToken's refresh path per user - two
// concurrent callers (e.g. two browser tabs, or a live request overlapping
// a batch job) both seeing the same expired token would otherwise both
// redeem the same encrypted refresh token against Spotify at once, and
// their two SaveSpotifyTokens writes would race on whichever lands last.
var refreshLocks struct {
	mu   sync.Mutex
	byID map[int64]*sync.Mutex
}

func refreshLockFor(userID int64) *sync.Mutex {
	refreshLocks.mu.Lock()
	defer refreshLocks.mu.Unlock()
	if refreshLocks.byID == nil {
		refreshLocks.byID = map[int64]*sync.Mutex{}
	}
	l, ok := refreshLocks.byID[userID]
	if !ok {
		l = &sync.Mutex{}
		refreshLocks.byID[userID] = l
	}
	return l
}

// GetToken returns a valid, decrypted Spotify access token for userID,
// refreshing it first if expired. Returns ("", nil) - not an error - if the
// user has never connected Spotify.
func GetToken(ctx context.Context, sqlDB *sql.DB, secret string, userID int64) (string, error) {
	tokens, err := db.GetSpotifyTokens(sqlDB, userID)
	if err != nil {
		return "", err
	}
	if tokens == nil {
		return "", nil
	}
	if time.Now().Add(60*time.Second).UnixMilli() < tokens.ExpiresAt {
		return crypto.Decrypt(tokens.AccessToken, secret)
	}

	lock := refreshLockFor(userID)
	lock.Lock()
	defer lock.Unlock()

	// Re-read rather than trusting the copy read above: another goroutine
	// may have already refreshed (and saved) it while this one waited for
	// the lock, in which case there's nothing left to do here.
	tokens, err = db.GetSpotifyTokens(sqlDB, userID)
	if err != nil {
		return "", err
	}
	if tokens == nil {
		return "", nil
	}
	if time.Now().Add(60*time.Second).UnixMilli() < tokens.ExpiresAt {
		return crypto.Decrypt(tokens.AccessToken, secret)
	}
	if !tokens.RefreshToken.Valid || tokens.RefreshToken.String == "" {
		return "", nil
	}
	return refreshToken(ctx, sqlDB, secret, userID, tokens.RefreshToken.String)
}

// refreshToken refreshes the stored token, with self-healing behavior: a
// decryption failure means SESSION_SECRET
// changed since these were encrypted, so the now-unusable credentials are
// cleared rather than left to fail the same way on every future call.
func refreshToken(ctx context.Context, sqlDB *sql.DB, secret string, userID int64, encryptedRefreshToken string) (string, error) {
	clientID, clientSecret, err := getCredentials(sqlDB, secret, userID)
	if err != nil {
		if errors.Is(err, errDecryptCredentials) {
			logging.Check(db.ClearSpotifyCredentials(sqlDB, userID))
		}
		return "", err
	}

	refreshTok, err := crypto.Decrypt(encryptedRefreshToken, secret)
	if err != nil {
		logging.Check(db.ClearSpotifyTokens(sqlDB, userID))
		return "", fmt.Errorf("failed to decrypt Spotify refresh token: %w", err)
	}

	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshTok}}
	tokens, err := requestToken(ctx, clientID, clientSecret, form)
	if err != nil {
		var tokErr *TokenError
		if errors.As(err, &tokErr) && tokErr.Permanent() {
			logging.Check(db.ClearSpotifyTokens(sqlDB, userID))
		}
		return "", err
	}

	newRefreshToken := encryptedRefreshToken
	if tokens.RefreshToken != "" {
		newRefreshToken, err = crypto.Encrypt(tokens.RefreshToken, secret)
		if err != nil {
			return "", err
		}
	}
	encryptedAccess, err := crypto.Encrypt(tokens.AccessToken, secret)
	if err != nil {
		return "", err
	}
	expiresAt := time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	if err := db.SaveSpotifyTokens(sqlDB, userID, encryptedAccess, newRefreshToken, expiresAt); err != nil {
		return "", err
	}
	return tokens.AccessToken, nil
}

type cachedClientToken struct {
	token     string
	expiresAt time.Time
}

// clientCredentialsCache caches Client Credentials tokens keyed by clientID so
// users with their own Spotify app credentials do not share another user's token.
var clientCredentialsCache struct {
	mu         sync.Mutex
	byClientID map[string]cachedClientToken
}

// GetClientCredentialsToken returns a Spotify access token via the Client
// Credentials grant (no user OAuth - reads only public catalog/chart data).
func GetClientCredentialsToken(ctx context.Context, sqlDB *sql.DB, secret string, userID int64, appClientID, appClientSecret string) (string, error) {
	clientID, clientSecret := appClientID, appClientSecret
	if userID != 0 {
		if uID, uSecret, err := getCredentials(sqlDB, secret, userID); err == nil {
			clientID, clientSecret = uID, uSecret
		}
	}
	if clientID == "" || clientSecret == "" {
		return "", nil
	}

	clientCredentialsCache.mu.Lock()
	if cached, ok := clientCredentialsCache.byClientID[clientID]; ok && cached.token != "" && time.Now().Add(60*time.Second).Before(cached.expiresAt) {
		clientCredentialsCache.mu.Unlock()
		return cached.token, nil
	}
	clientCredentialsCache.mu.Unlock()

	form := url.Values{"grant_type": {"client_credentials"}}
	tokens, err := requestToken(ctx, clientID, clientSecret, form)
	if err != nil {
		return "", err
	}

	clientCredentialsCache.mu.Lock()
	if clientCredentialsCache.byClientID == nil {
		clientCredentialsCache.byClientID = map[string]cachedClientToken{}
	}
	clientCredentialsCache.byClientID[clientID] = cachedClientToken{
		token:     tokens.AccessToken,
		expiresAt: time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second),
	}
	clientCredentialsCache.mu.Unlock()

	return tokens.AccessToken, nil
}

var (
	spotifyHTTPClient = &http.Client{Timeout: 15 * time.Second}
	spotifyTokenURL   = "https://accounts.spotify.com/api/token"
)

// TokenError represents an HTTP error returned by Spotify's token endpoint.
type TokenError struct {
	Status  int
	Code    string
	Message string
}

func (e *TokenError) Error() string { return e.Message }

func (e *TokenError) Permanent() bool {
	return e.Code == "invalid_grant" || e.Code == "invalid_client" ||
		(e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests && e.Status != http.StatusRequestTimeout)
}

func requestToken(ctx context.Context, clientID, clientSecret string, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, spotifyTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(clientID+":"+clientSecret)))

	resp, err := spotifyHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var errBody struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&errBody)
		msg := errBody.ErrorDescription
		if msg == "" {
			msg = fmt.Sprintf("token request failed: status %d", resp.StatusCode)
		}
		return nil, &TokenError{Status: resp.StatusCode, Code: errBody.Error, Message: msg}
	}
	var tokens tokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tokens); err != nil {
		return nil, err
	}
	return &tokens, nil
}
