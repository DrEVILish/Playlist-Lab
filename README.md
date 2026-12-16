# Playlist Lab

A self-hosted Go + htmx web app for managing Plex music playlists, smart mixes, Kometa-style collections, external playlist imports, scheduled refreshes, and missing-track downloads.

## Features

- **Playlists & Editor** — Browse, filter, preview, edit, reorder, share, and export Plex playlists.
- **Imports & Charts** — One-click chart imports and link/file imports from Spotify, Apple Music, Deezer, YouTube, Tidal, Qobuz, Last.fm, ListenBrainz, Billboard, ARIA, CSV/M3U files, or AI prompts.
- **Scheduled Refreshes & Smart Mixes** — Keep imported playlists, generated mixes, and dynamic collections synced on a schedule.
- **Missing Track Recovery** — Retry Plex matching, manually rematch tracks, or download missing tracks via built-in Deezer/deemix and Lidarr.
- **Admin & Observability** — Structured `slog` logging with live-tail SSE, search/level filtering, CSV export, and automatic secret redaction.
- **Themes** — Bundled [ftl-themes](https://github.com/DrEVILish/ftl-themes) with 54 selectable themes and light/dark variants.

## Requirements

- **Go 1.26+** (to build from source)
- **Plex Media Server**
- **[Obscura](https://github.com/h4ckf0r0day/obscura)** *(optional — only needed for browser-backed Spotify, Apple Music, Letterboxd, or IMDb imports)*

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

See [`.env.example`](.env.example) for all environment variables (including `PORT`, `DATABASE_PATH`, `LOG_DIR`, `LOG_LEVEL`, `SESSION_SECRET`, and `TRUST_PROXY`).

Optional integrations — Deemix ARL, Lidarr, YouTube OAuth, Spotify OAuth, TMDb, TVDb, Trakt, and AI providers — can be configured live in **Settings → Admin**.

## Development & Testing

```bash
go vet ./...
go test -race ./...
```

### Updating Themes

Theme bundles are embedded in the binary under `static/themes/`. To refresh from upstream `ftl-themes`, update the pinned commit in `scripts/fetch-themes.sh` and run:

```bash
./scripts/fetch-themes.sh
```
