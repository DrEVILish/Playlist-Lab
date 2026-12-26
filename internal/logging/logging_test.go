package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetup_WritesCombinedAndErrorLogs(t *testing.T) {
	dir := t.TempDir()

	closeLogs, err := Setup(dir, "info")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer closeLogs()

	slog.Info("informational line", "k", "v")
	slog.Error("boom", "k", "v2")

	combined, err := os.ReadFile(filepath.Join(dir, combinedLog))
	if err != nil {
		t.Fatalf("reading combined.log: %v", err)
	}
	if !strings.Contains(string(combined), "informational line") {
		t.Error("combined.log missing info-level line")
	}
	if !strings.Contains(string(combined), "boom") {
		t.Error("combined.log missing error-level line")
	}

	errOut, err := os.ReadFile(filepath.Join(dir, errorLog))
	if err != nil {
		t.Fatalf("reading error.log: %v", err)
	}
	if strings.Contains(string(errOut), "informational line") {
		t.Error("error.log should not contain an info-level line")
	}
	if !strings.Contains(string(errOut), "boom") {
		t.Error("error.log missing the error-level line")
	}
}

func TestSetup_LevelFiltersBelowThreshold(t *testing.T) {
	dir := t.TempDir()
	closeLogs, err := Setup(dir, "warn")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer closeLogs()

	slog.Debug("should not appear")
	slog.Info("should not appear either")
	slog.Warn("should appear")

	combined, err := os.ReadFile(filepath.Join(dir, combinedLog))
	if err != nil {
		t.Fatalf("reading combined.log: %v", err)
	}
	if strings.Contains(string(combined), "should not appear") {
		t.Error("combined.log contains a line below the configured level")
	}
	if !strings.Contains(string(combined), "should appear") {
		t.Error("combined.log missing a line at the configured level")
	}
}

func TestParseLevel(t *testing.T) {
	tests := map[string]slog.Level{
		"debug": slog.LevelDebug,
		"info":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
		"":      slog.LevelInfo,
		"bogus": slog.LevelInfo,
	}
	for in, want := range tests {
		if got := ParseLevel(in); got != want {
			t.Errorf("ParseLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestRedactAttr_AndBroadcasterUnsubscribe(t *testing.T) {
	if got := redactAttr(nil, slog.String("deemix_arl", "secret123")).Value.String(); got != "[REDACTED]" {
		t.Errorf("deemix_arl = %q, want [REDACTED]", got)
	}
	if got := redactAttr(nil, slog.String("lidarr_api_key", "abc")).Value.String(); got != "[REDACTED]" {
		t.Errorf("lidarr_api_key = %q, want [REDACTED]", got)
	}
	u, _ := url.Parse("https://plex.local/library?X-Plex-Token=topsecret&foo=bar")
	if got := redactAttr(nil, slog.Any("url", u)).Value.String(); strings.Contains(got, "topsecret") || !strings.Contains(got, "foo=bar") {
		t.Errorf("url redaction = %q", got)
	}
	errAttr := redactAttr(nil, slog.Any("error", errors.New("GET https://x?api_key=mykey failed")))
	if got := errAttr.Value.String(); strings.Contains(got, "mykey") {
		t.Errorf("error redaction = %q", got)
	}

	// Double unsubscribe must not panic.
	_, unsub := Subscribe()
	unsub()
	unsub()
}

func TestClearClosesLiveWritersAndAvoidsNulPadding(t *testing.T) {
	dir := t.TempDir()
	closeLogs, err := Setup(dir, "info")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer closeLogs()

	slog.Info("before clear", "payload", strings.Repeat("x", 4096))
	if failed := Clear(dir); failed != 0 {
		t.Fatalf("Clear failed = %d, want 0", failed)
	}
	slog.Info("after clear")

	data, err := os.ReadFile(filepath.Join(dir, combinedLog))
	if err != nil {
		t.Fatalf("reading combined.log: %v", err)
	}
	if bytes.ContainsRune(data, 0) {
		t.Fatalf("combined.log contains NUL padding after Clear (%d bytes)", len(data))
	}
	var parsed map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &parsed); err != nil {
		t.Fatalf("combined.log not valid JSON after Clear: %v (raw=%q)", err, string(data))
	}
	if parsed["msg"] != "after clear" {
		t.Fatalf("parsed msg = %v, want 'after clear'", parsed["msg"])
	}
}
