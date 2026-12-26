// Package logging sets up slog: console output plus size-rotated
// combined.log and error.log files under LOG_DIR, so ops tooling/log-shipping
// can rely on those file paths.
package logging

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/natefinch/lumberjack.v2"
)

// maxSizeMB/maxBackups: each log file rotates at 5MB, keeping 5 files.
const (
	maxSizeMB   = 5
	maxBackups  = 5
	combinedLog = "combined.log"
	errorLog    = "error.log"
)

// ParseLevel maps the LOG_LEVEL env var (error/warn/info/debug) to an
// slog.Level; anything else maps to info.
func ParseLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Levels are the selectable log levels offered by the admin Logs tab,
// ordered least to most severe.
var Levels = []string{"debug", "info", "warn", "error"}

// level is shared by the stdout and combined.log handlers so an admin
// changing the level at runtime takes effect immediately for both, without
// rebuilding the logger or
// restarting. error.log is deliberately not wired to it - it only ever
// carries errors regardless of what the rest of the app is set to.
var level = new(slog.LevelVar)

// SetLevel changes the active log level. Unknown names are rejected rather
// than silently falling back to info, so a typo in the admin UI can't
// quietly turn a debug session back down.
func SetLevel(name string) error {
	for _, l := range Levels {
		if l == name {
			level.Set(ParseLevel(name))
			return nil
		}
	}
	return fmt.Errorf("unknown log level %q, want one of %v", name, Levels)
}

// CurrentLevel is the active level's name, for rendering the admin UI's
// current selection.
func CurrentLevel() string {
	switch level.Level() {
	case slog.LevelDebug:
		return "debug"
	case slog.LevelWarn:
		return "warn"
	case slog.LevelError:
		return "error"
	default:
		return "info"
	}
}

// Setup wires slog's default logger to write to stdout (text, for the
// systemd journal) plus size-rotated combined.log
// (all levels at or above the configured one) and error.log (errors only)
// under logDir. The returned close func flushes/closes the log files; call
// it before the process exits normally (a crash/kill won't run it).
func Setup(logDir, level string) (close func() error, err error) {
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	SetLevel(level) //nolint:errcheck // an unknown LOG_LEVEL keeps the info default, as before

	combined := &lumberjack.Logger{Filename: filepath.Join(logDir, combinedLog), MaxSize: maxSizeMB, MaxBackups: maxBackups}
	errFile := &lumberjack.Logger{Filename: filepath.Join(logDir, errorLog), MaxSize: maxSizeMB, MaxBackups: maxBackups}

	handler := slog.NewMultiHandler(
		slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: levelVar(), AddSource: true, ReplaceAttr: redactAttr}),
		slog.NewJSONHandler(combined, &slog.HandlerOptions{Level: levelVar(), AddSource: true, ReplaceAttr: redactAttr}),
		slog.NewJSONHandler(errFile, &slog.HandlerOptions{Level: slog.LevelError, AddSource: true, ReplaceAttr: redactAttr}),
		// live's JSON shape/level floor matches combined.log's handler
		// exactly (parseEntry, admin_logs.go, parses either one the same
		// way) - it just publishes to Subscribe()'s channels instead of a
		// file, for the admin Logs tab's SSE live-tail.
		slog.NewJSONHandler(live, &slog.HandlerOptions{Level: levelVar(), AddSource: true, ReplaceAttr: redactAttr}),
	)
	slog.SetDefault(slog.New(handler))

	return func() error {
		return errors.Join(combined.Close(), errFile.Close())
	}, nil
}

// levelVar exposes the shared LevelVar as an slog.Leveler for handler
// options; naming it apart from the Setup parameter keeps that shadowing
// obvious rather than accidental.
func levelVar() slog.Leveler { return level }

var sensitiveQueryRe = regexp.MustCompile(`(?i)([?&](?:x-plex-token|arl|api_?key|access_token|refresh_token|client_secret|token)=)([^&\s"']+)`)

func isSensitiveKey(key string) bool {
	k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
	for _, sub := range []string{"token", "secret", "password", "apikey", "authorization", "cookie"} {
		if strings.Contains(k, sub) {
			return true
		}
	}
	return k == "arl" || strings.HasSuffix(k, "arl")
}

// redactAttr masks secret attribute values and scrubs known credential query
// parameters from logged strings/errors/stringers before any handler writes them.
// It also shortens slog's own source location to "caller": "handlers/auth.go:42".
func redactAttr(_ []string, a slog.Attr) slog.Attr {
	if src, ok := a.Value.Any().(*slog.Source); ok && a.Key == slog.SourceKey {
		return slog.String("caller", fmt.Sprintf("%s/%s:%d", filepath.Base(filepath.Dir(src.File)), filepath.Base(src.File), src.Line))
	}
	if isSensitiveKey(a.Key) {
		return slog.String(a.Key, "[REDACTED]")
	}
	if a.Value.Kind() == slog.KindString {
		s := a.Value.String()
		if scrubbed := sensitiveQueryRe.ReplaceAllString(s, "${1}[REDACTED]"); scrubbed != s {
			return slog.String(a.Key, scrubbed)
		}
	} else if a.Value.Kind() == slog.KindAny {
		switch v := a.Value.Any().(type) {
		case error:
			if v != nil {
				s := v.Error()
				if scrubbed := sensitiveQueryRe.ReplaceAllString(s, "${1}[REDACTED]"); scrubbed != s {
					return slog.String(a.Key, scrubbed)
				}
			}
		case fmt.Stringer:
			if v != nil {
				s := v.String()
				if scrubbed := sensitiveQueryRe.ReplaceAllString(s, "${1}[REDACTED]"); scrubbed != s {
					return slog.String(a.Key, scrubbed)
				}
			}
		}
	}
	return a
}
