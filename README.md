# Playlist Lab

A self-hosted Go web app for managing Plex music playlists, smart mixes, Kometa-style collections, external playlist imports, scheduled refreshes, and missing-track downloads.

## Features

- **Playlists & Editor** — Browse, filter, preview, edit, reorder, share, and export Plex playlists.
- **Imports & Cross-Imports** — Import from Spotify, Apple Music, Deezer, YouTube/YouTube Music, Tidal, Qobuz, Last.fm, ListenBrainz, Billboard/ARIA charts, CSV/M3U files, or AI prompts.
- **Scheduled Refreshes & Mixes** — Keep imported playlists, mixes, and collections automatically synced on a schedule.
- **Missing Track Recovery** — Retry matches against Plex, manually rematch, or download via built-in Deezer/deemix and Lidarr.
- **Themes** — Powered by [ftl-themes](https://github.com/DrEVILish/ftl-themes) with user-selectable themes and light/dark variants.

## Requirements

- Go 1.26+ (to build from source)
- A Plex Media Server
- Chromium (optional, only for browser-backed Spotify/Apple Music/Letterboxd/IMDb imports)

## Quick Start

```bash
cp .env.example .env
# Edit .env and set SESSION_SECRET (e.g. `openssl rand -hex 32`)

go build -o bin/playlist-lab-server ./cmd/server
set -a; . ./.env; set +a
./bin/playlist-lab-server
```

Open `http://localhost:3001` and sign in with your Plex account. The first user to sign in becomes the admin.

## Configuration

See [`.env.example`](.env.example) for all environment variables. Optional integrations (Deemix ARL, Lidarr, YouTube OAuth, TMDb/TVDb/Trakt) can also be configured live in **Settings → Admin**.

## Updating Themes

Theme bundles are embedded in the binary via `static/themes/`. To refresh from upstream `ftl-themes`, update the pinned revision in `scripts/fetch-themes.sh` and run:

```bash
./scripts/fetch-themes.sh
```
