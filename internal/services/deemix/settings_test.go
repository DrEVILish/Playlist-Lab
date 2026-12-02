package deemix

import (
	"path/filepath"
	"testing"

	"github.com/drevilish/playlist-lab/internal/db"
)

func TestLoadSettings_PartialAndCorruptJSONPreserveDefaults(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "deemix-settings.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer sqlDB.Close()

	defaults := DefaultSettings()

	// Partial JSON overrides only specified fields; omitted fields keep defaults.
	if err := db.SetAdminConfig(sqlDB, adminConfigKeySettings, `{"maxBitrate":"3"}`); err != nil {
		t.Fatalf("SetAdminConfig partial: %v", err)
	}
	got := LoadSettings(sqlDB)
	if got.MaxBitrate != "3" {
		t.Fatalf("MaxBitrate = %q, want 3", got.MaxBitrate)
	}
	if got.TracknameTemplate != defaults.TracknameTemplate || got.QueueConcurrency != defaults.QueueConcurrency {
		t.Fatalf("omitted fields were zeroed instead of keeping defaults: got=%+v defaults=%+v", got, defaults)
	}

	// Corrupt JSON falls back cleanly to DefaultSettings.
	if err := db.SetAdminConfig(sqlDB, adminConfigKeySettings, `{not-json`); err != nil {
		t.Fatalf("SetAdminConfig corrupt: %v", err)
	}
	got = LoadSettings(sqlDB)
	if got.MaxBitrate != defaults.MaxBitrate || got.TracknameTemplate != defaults.TracknameTemplate {
		t.Fatalf("corrupt JSON did not fall back to defaults: got=%+v", got)
	}
}
