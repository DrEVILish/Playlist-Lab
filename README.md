# Playlist Lab

A self-hosted Go + htmx web app for managing Plex music playlists — importing, matching, editing, exporting, scheduling refreshes, building smart mixes, and organizing Plex collections.

## Features

- **Playlists & Editor** — Browse, filter, sort, preview, edit, drag-to-reorder, merge, share (including Plex Home copies), and back up/restore Plex playlists.
- **Importing & Charts** — One-click chart imports and link or file imports from Spotify, Apple Music, Deezer, YouTube, Amazon Music, Tidal, Qobuz, Last.fm, ListenBrainz, Billboard, ARIA, CSV/M3U files, or AI prompts.
- **Smart Track Matching** — Multi-tier matching against your Plex library with Unicode/diacritic normalization, alternate-version filtering, remembered manual matches, and missing-track review/retry.
- **Cross-Platform Exporting** — Export Plex playlists to YouTube with interactive match review, candidate search, and live progress streaming.
- **Smart Mixes & Playlists** — Generate Daily, Weekly, Mood, Genre Blend, Workout, Deep Cuts, Artist Journey, and Custom Mixes, plus smart playlists with fuzzy library autocomplete.
- **Collections & Dynamic Sets** — Manage manual, rule-based, dynamic facet, and external-list Plex collections (TMDb, TVDb, Trakt, IMDb, Letterboxd).
- **Scheduled Refreshes** — Automatically keep imported playlists, merged sources, generated mixes, and collections synced on a schedule.
- **Admin & Observability** — Multi-user Plex auth with session management, structured `slog` logging with live-tail SSE, search/level filtering, CSV export, and automatic secret redaction.
- **Themes** — Bundled [ftl-themes](https://github.com/DrEVILish/ftl-themes) with 54 selectable themes and light/dark variants.

## Requirements

- **Go 1.27+** (to build from source)
- **Plex Media Server**
- **[Obscura](https://github.com/h4ckf0r0day/obscura)** *(optional — only needed for browser-backed Spotify, Apple Music, Amazon Music, Tidal, Qobuz, Letterboxd, or IMDb imports)*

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

See [`.env.example`](.env.example) for environment variables (including `PORT`, `DATABASE_PATH`, `LOG_DIR`, `LOG_LEVEL`, `SESSION_SECRET`, and `TRUST_PROXY`).

Optional integrations — YouTube OAuth, Spotify OAuth, TMDb, TVDb, Trakt, and AI providers (Gemini / Grok) — can be configured live in **Settings**.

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
