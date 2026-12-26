package plex

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/drevilish/playlist-lab/internal/adapters"
	"github.com/drevilish/playlist-lab/internal/auth"
	"github.com/drevilish/playlist-lab/internal/db"
	plexsvc "github.com/drevilish/playlist-lab/internal/services/plex"
)

// Source imports playlists from the user's own Plex library.
type Source struct {
	DB   *sql.DB
	Auth *auth.PlexClient
}

func NewSource(sqlDB *sql.DB, authClient *auth.PlexClient) *Source {
	return &Source{DB: sqlDB, Auth: authClient}
}

func (s *Source) Meta() adapters.ServiceMeta {
	return adapters.ServiceMeta{ID: "plex", Name: "Plex"}
}

func toPlaylistInfo(p plexsvc.Playlist) adapters.PlaylistInfo {
	return adapters.PlaylistInfo{ID: p.RatingKey, Name: p.Title, TrackCount: p.LeafCount, CoverURL: p.Composite}
}

func (s *Source) ListPlaylists(ctx context.Context, userID int64) ([]adapters.PlaylistInfo, error) {
	userServer, err := db.GetUserMusicServer(s.DB, userID)
	if err != nil {
		return nil, err
	}
	if userServer == nil {
		return nil, fmt.Errorf("no Plex server configured for this user")
	}
	user, err := db.GetUserByID(s.DB, userID)
	if err != nil {
		return nil, err
	}

	client := plexsvc.NewClient(userServer.ServerURL, plexsvc.ResolveToken(user.PlexToken, userServer.AccessToken.String), s.Auth.ClientID, "Playlist Lab")
	playlists, err := client.GetPlaylists()
	if err != nil {
		return nil, err
	}

	var out []adapters.PlaylistInfo
	for _, p := range playlists {
		if p.PlaylistType == "audio" {
			out = append(out, toPlaylistInfo(p))
		}
	}
	return out, nil
}

// FetchTracks reads the tracks of one Plex playlist by its ratingKey.
func (s *Source) FetchTracks(ctx context.Context, playlistURLOrID string, userID int64) (adapters.PlaylistInfo, []adapters.TrackInfo, error) {
	userServer, err := db.GetUserMusicServer(s.DB, userID)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	if userServer == nil {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("no Plex server configured for this user")
	}
	user, err := db.GetUserByID(s.DB, userID)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	token := plexsvc.ResolveToken(user.PlexToken, userServer.AccessToken.String)
	playlistID := playlistURLOrID

	client := plexsvc.NewClient(userServer.ServerURL, token, s.Auth.ClientID, "Playlist Lab")

	playlists, err := client.GetPlaylists()
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}
	var plexPlaylist *plexsvc.Playlist
	for i := range playlists {
		if playlists[i].RatingKey == playlistID {
			plexPlaylist = &playlists[i]
			break
		}
	}
	if plexPlaylist == nil {
		return adapters.PlaylistInfo{}, nil, fmt.Errorf("playlist %s not found on Plex server", playlistID)
	}

	tracks, err := client.GetPlaylistTracks(playlistID)
	if err != nil {
		return adapters.PlaylistInfo{}, nil, err
	}

	trackInfos := make([]adapters.TrackInfo, len(tracks))
	for i, t := range tracks {
		trackInfos[i] = adapters.TrackInfo{Title: t.Title, Artist: t.DisplayArtist(), Album: t.ParentTitle}
	}

	return toPlaylistInfo(*plexPlaylist), trackInfos, nil
}
