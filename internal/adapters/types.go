// Package adapters defines a common
// interface every source/target music-service integration implements, plus
// a registry that wraps non-Plex adapters' bulk I/O in the app-wide
// external-service concurrency limiter.
package adapters

import "context"

type TrackInfo struct {
	Title  string
	Artist string
	Album  string
}

type PlaylistInfo struct {
	ID         string
	Name       string
	TrackCount int
	CoverURL   string
}

type MatchResult struct {
	SourceTrack      TrackInfo
	TargetTrackID    string
	TargetTitle      string
	TargetArtist     string
	TargetAlbum      string
	TargetResolution string
	IsStaticImage    bool
	Confidence       float64
	Matched          bool
	Skipped          bool
}

type ServiceMeta struct {
	ID   string
	Name string
}

// SourceAdapter is a platform a playlist can be imported from. Optional
// capabilities (listing/searching playlists, the *Unauthenticated variants)
// are the small additional interfaces below, checked via type assertion -
// avoids one bloated interface every adapter must stub.
type SourceAdapter interface {
	Meta() ServiceMeta
	FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (PlaylistInfo, []TrackInfo, error)
}

type PlaylistLister interface {
	ListPlaylists(ctx context.Context, userID int64) ([]PlaylistInfo, error)
}

// TargetAdapter is a platform a playlist can be exported/matched to.
type TargetAdapter interface {
	Meta() ServiceMeta
	SearchCatalog(ctx context.Context, query string, userID int64, allowLive, allowStatic bool) ([]MatchResult, error)
	MatchTracks(ctx context.Context, tracks []TrackInfo, userID int64, progress func(current, total int), isCancelled func() bool) ([]MatchResult, error)
	CreatePlaylist(ctx context.Context, name string, matches []MatchResult, userID int64) (playlistID, playlistName string, trackCount int, err error)
}

// OAuthCapable is implemented by target adapters that authenticate via
// OAuth (most non-Plex targets).
type OAuthCapable interface {
	GetOAuthURL(ctx context.Context, userID int64, redirectURI string) (string, error)
	HandleOAuthCallback(ctx context.Context, code string, userID int64, redirectURI string) error
	HasValidConnection(ctx context.Context, userID int64) (bool, error)
	RevokeConnection(ctx context.Context, userID int64) error
}
