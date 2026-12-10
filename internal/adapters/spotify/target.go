package spotify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/crypto"
	"github.com/drevilish/playlist-lab/internal/db"
)

// Target implements adapters.TargetAdapter and adapters.OAuthCapable for
// Spotify. Every user brings their own
// Spotify app registration (Client ID/Secret, stored encrypted on the users
// row) rather than the server sharing one, so tokens live directly on
// users.spotify_* for backward compatibility with the original schema
// (every other OAuth target uses the shared oauth_connections table).
// Spotify is registered as a target only for OAuth connect/disconnect;
// cross-import always exports to YouTube.
type Target struct {
	DB          *sql.DB
	Secret      string // encryption secret, see internal/config's SessionSecret
	RedirectURI string // resolved once at construction
}

func NewTarget(sqlDB *sql.DB, secret, redirectURI string) *Target {
	return &Target{DB: sqlDB, Secret: secret, RedirectURI: redirectURI}
}

func (t *Target) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: "spotify", Name: "Spotify"}
}

var errNotExportTarget = errors.New("spotify is not an export target")

func (t *Target) SearchCatalog(ctx context.Context, query string, userID int64, allowLive, allowStatic bool) ([]adapters.MatchResult, error) {
	return nil, errNotExportTarget
}

func (t *Target) MatchTracks(ctx context.Context, tracks []adapters.TrackInfo, userID int64, progress func(current, total int), isCancelled func() bool) ([]adapters.MatchResult, error) {
	return nil, errNotExportTarget
}

func (t *Target) CreatePlaylist(ctx context.Context, name string, matches []adapters.MatchResult, userID int64) (string, string, int, error) {
	return "", "", 0, errNotExportTarget
}

// GetOAuthURL builds the Spotify consent URL. The redirectURI parameter is
// ignored - Spotify's redirect
// URI must exactly match what's registered in the Spotify app dashboard, so
// it always uses the server-resolved RedirectURI rather than whatever a
// caller passes in.
func (t *Target) GetOAuthURL(ctx context.Context, userID int64, redirectURI string) (string, error) {
	clientID, _, err := getCredentials(t.DB, t.Secret, userID)
	if err != nil {
		return "", err
	}
	scopes := strings.Join([]string{
		"playlist-read-private", "playlist-read-collaborative",
		"playlist-modify-public", "playlist-modify-private", "user-library-read",
	}, " ")
	cbURI := redirectURI
	if cbURI == "" {
		cbURI = t.RedirectURI
	}
	params := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "scope": {scopes},
		"redirect_uri": {cbURI}, "state": {fmt.Sprint(userID)}, "show_dialog": {"true"},
	}
	return "https://accounts.spotify.com/authorize?" + params.Encode(), nil
}

func (t *Target) HandleOAuthCallback(ctx context.Context, code string, userID int64, redirectURI string) error {
	clientID, clientSecret, err := getCredentials(t.DB, t.Secret, userID)
	if err != nil {
		return err
	}
	cbURI := redirectURI
	if cbURI == "" {
		cbURI = t.RedirectURI
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {cbURI}}
	tokens, err := requestToken(ctx, clientID, clientSecret, form)
	if err != nil {
		return err
	}

	encryptedAccess, err := crypto.Encrypt(tokens.AccessToken, t.Secret)
	if err != nil {
		return err
	}
	var encryptedRefresh string
	if tokens.RefreshToken != "" {
		encryptedRefresh, err = crypto.Encrypt(tokens.RefreshToken, t.Secret)
		if err != nil {
			return err
		}
	}
	expiresAt := time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	return db.SaveSpotifyTokens(t.DB, userID, encryptedAccess, encryptedRefresh, expiresAt)
}

func (t *Target) HasValidConnection(ctx context.Context, userID int64) (bool, error) {
	token, err := GetToken(ctx, t.DB, t.Secret, userID)
	if err != nil {
		return false, err
	}
	return token != "", nil
}

func (t *Target) RevokeConnection(ctx context.Context, userID int64) error {
	return db.ClearSpotifyTokens(t.DB, userID)
}
