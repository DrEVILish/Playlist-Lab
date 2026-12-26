// Package config parses the app's environment variables. The names are
// kept stable so existing systemd units and .env files keep working
// without a config migration.
package config

import (
	"log/slog"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// defaultSessionSecret is the fallback used when SESSION_SECRET is unset. It
// is baked into existing encrypted data (see the SessionSecret
// field doc), so it can never be changed - only guarded against in
// production, where a well-known key protecting stored OAuth tokens/API
// keys would be a real vulnerability.
const defaultSessionSecret = "default-secret-change-in-production"

type Config struct {
	NodeEnv      string
	Port         string
	Host         string
	DatabasePath string
	LogLevel     string
	LogDir       string

	SessionSecret  string
	TrustedProxies []netip.Prefix
	CookieSecure   bool

	PlexClientID string

	SpotifyClientID     string
	SpotifyClientSecret string
	SpotifyRedirectURI  string

	YouTubeClientID     string
	YouTubeClientSecret string
	YouTubeRedirectURI  string

	DevNoAuth bool

	EnableJobs              bool
	EnableCacheCleanup      bool
	EnableScheduleChecker   bool
	ScheduleCheckerSchedule string

	// Deemix (internal/services/deemix) talks to Deezer directly - no
	// separate deemix-server process/URL to configure anymore. DeemixArl is
	// only the startup fallback used when admin_config has no "deemix_arl"
	// row yet - once the admin saves it via /admin (Deemix tab),
	// cmd/server/main.go's admin_config lookup takes over and this value is
	// never read again.
	DeemixArl              string
	EnableDeemixArlCheck   bool
	DeemixArlCheckSchedule string

	// Lidarr - same admin_config-overrides-env-fallback
	// behavior as DeemixArl above ("lidarr_url"/"lidarr_api_key" keys).
	LidarrURL    string
	LidarrAPIKey string

	// LastFMAPIKey overrides lastfm.go's public fallback key for Last.fm chart/tag fetches.
	LastFMAPIKey string

	// ObscuraBin overrides the obscura executable path used for headless scrapes.
	ObscuraBin string
}

func Load() Config {
	nodeEnv := getEnv("NODE_ENV", "development")
	return Config{
		NodeEnv:      nodeEnv,
		Port:         getEnv("PORT", "3001"),
		Host:         getEnv("HOST", "0.0.0.0"),
		DatabasePath: getEnv("DATABASE_PATH", "./data/playlist-lab.db"),
		LogLevel:     getEnv("LOG_LEVEL", "info"),
		LogDir:       getEnv("LOG_DIR", "./logs"),

		// Must never change: it's also used to derive the AES key for
		// values (OAuth tokens, API keys) already encrypted in existing
		// databases - a different default here would make every such value
		// permanently undecryptable.
		SessionSecret:  getEnv("SESSION_SECRET", defaultSessionSecret),
		TrustedProxies: parseTrustedProxies(os.Getenv("TRUST_PROXY")),
		CookieSecure:   getBool("COOKIE_SECURE", nodeEnv == "production"),

		PlexClientID: getEnv("PLEX_CLIENT_ID", "playlist-lab-server"),

		SpotifyClientID:     getEnv("SPOTIFY_CLIENT_ID", ""),
		SpotifyClientSecret: getEnv("SPOTIFY_CLIENT_SECRET", ""),
		SpotifyRedirectURI:  getEnv("SPOTIFY_REDIRECT_URI", ""),

		YouTubeClientID:     getEnv("YOUTUBE_CLIENT_ID", ""),
		YouTubeClientSecret: getEnv("YOUTUBE_CLIENT_SECRET", ""),
		YouTubeRedirectURI:  getEnv("YOUTUBE_REDIRECT_URI", ""),

		DevNoAuth: getBool("DEV_NO_AUTH", false),

		EnableJobs:              getBool("ENABLE_JOBS", false),
		EnableCacheCleanup:      getBool("ENABLE_CACHE_CLEANUP", true),
		EnableScheduleChecker:   getBool("ENABLE_SCHEDULE_CHECKER", true),
		ScheduleCheckerSchedule: getEnv("SCHEDULE_CHECKER_SCHEDULE", "0,10,20,30,40,50 * * * *"), // every 10 minutes

		DeemixArl:              getEnv("DEEMIX_ARL", ""),
		EnableDeemixArlCheck:   getBool("ENABLE_DEEMIX_ARL_CHECK", true),
		DeemixArlCheckSchedule: getEnv("DEEMIX_ARL_CHECK_SCHEDULE", "0 4 * * *"),

		LidarrURL:    strings.TrimSuffix(getEnv("LIDARR_URL", ""), "/"),
		LidarrAPIKey: getEnv("LIDARR_API_KEY", ""),
		LastFMAPIKey: strings.TrimSpace(getEnv("LASTFM_API_KEY", "")),
		ObscuraBin:   strings.TrimSpace(getEnv("OBSCURA_BIN", "")),
	}
}

func (c Config) IsProduction() bool {
	return c.NodeEnv == "production"
}

// UsingDefaultSessionSecret rejects the built-in key and the key shown in
// older copies of .env.example.
func (c Config) UsingDefaultSessionSecret() bool {
	switch strings.TrimSpace(c.SessionSecret) {
	case "", defaultSessionSecret, "change-this-to-a-random-string-in-production":
		return true
	default:
		return false
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getBool(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		slog.Warn("ignoring a setting that is not true or false", "key", key, "using", fallback)
		return fallback
	}
	return b
}

// TrustedProxyCIDRs returns TrustedProxies as canonical CIDR strings for chi's
// middleware.ClientIPFromXFF.
func (c Config) TrustedProxyCIDRs() []string {
	if len(c.TrustedProxies) == 0 {
		return nil
	}
	out := make([]string, len(c.TrustedProxies))
	for i, p := range c.TrustedProxies {
		out[i] = p.String()
	}
	return out
}

// parseTrustedProxies parses TRUST_PROXY: empty/"false"/"0" disables proxy
// trust; comma-separated IPs or CIDRs trust only those peers; legacy
// "true"/"1" trusts only loopback and logs a warning to pin the proxy IP.
func parseTrustedProxies(raw string) []netip.Prefix {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	switch strings.ToLower(trimmed) {
	case "false", "0", "no", "off":
		return nil
	case "true", "1":
		slog.Warn("TRUST_PROXY=true only trusts loopback; set TRUST_PROXY to your reverse proxy IP or CIDR (e.g. 192.168.10.120)")
		return []netip.Prefix{
			netip.MustParsePrefix("127.0.0.1/32"),
			netip.MustParsePrefix("::1/128"),
		}
	}
	var out []netip.Prefix
	for _, part := range strings.Split(trimmed, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if p, err := netip.ParsePrefix(entry); err == nil {
			out = append(out, p.Masked())
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			addr = addr.Unmap()
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		slog.Warn("ignoring invalid TRUST_PROXY entry", "value", entry)
	}
	return out
}
