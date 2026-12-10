package db

import (
	"strings"
	"testing"
)

func TestSecretFieldsEncryptedAtRestAndLegacyCompatible(t *testing.T) {
	sqlDB := newTestDB(t)
	SetEncryptionKey("test-session-secret-key")
	t.Cleanup(func() { SetEncryptionKey("") })

	u, err := CreateUser(sqlDB, "plex-1", "alice", "my-plex-token", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if u.PlexToken != "my-plex-token" {
		t.Fatalf("PlexToken = %q, want %q", u.PlexToken, "my-plex-token")
	}

	var rawToken string
	if err := sqlDB.QueryRow("SELECT plex_token FROM users WHERE id = ?", u.ID).Scan(&rawToken); err != nil {
		t.Fatalf("raw query: %v", err)
	}
	if !strings.HasPrefix(rawToken, encryptedSecretPrefix) || strings.Contains(rawToken, "my-plex-token") {
		t.Fatalf("plex_token was not encrypted at rest: %q", rawToken)
	}

	if err := SaveGeminiAPIKey(sqlDB, u.ID, "gemini-secret-123"); err != nil {
		t.Fatalf("SaveGeminiAPIKey: %v", err)
	}
	aiSettings, err := GetAISettings(sqlDB, u.ID)
	if err != nil {
		t.Fatalf("GetAISettings: %v", err)
	}
	if aiSettings.GeminiAPIKey != "gemini-secret-123" {
		t.Fatalf("GeminiAPIKey = %q, want %q", aiSettings.GeminiAPIKey, "gemini-secret-123")
	}

	if err := SetAdminConfig(sqlDB, "deemix_arl", "arl-secret-xyz"); err != nil {
		t.Fatalf("SetAdminConfig: %v", err)
	}
	var rawARL string
	if err := sqlDB.QueryRow("SELECT value FROM admin_config WHERE key = 'deemix_arl'").Scan(&rawARL); err != nil {
		t.Fatalf("raw admin_config query: %v", err)
	}
	if !strings.HasPrefix(rawARL, encryptedSecretPrefix) || strings.Contains(rawARL, "arl-secret-xyz") {
		t.Fatalf("deemix_arl was not encrypted at rest: %q", rawARL)
	}
	gotARL, ok, err := GetAdminConfig(sqlDB, "deemix_arl")
	if err != nil || !ok || gotARL != "arl-secret-xyz" {
		t.Fatalf("GetAdminConfig = (%q, %t, %v), want (arl-secret-xyz, true, nil)", gotARL, ok, err)
	}

	// Legacy plaintext rows remain readable when encryption is enabled.
	if _, err := sqlDB.Exec("UPDATE users SET plex_token = 'legacy-plain-token' WHERE id = ?", u.ID); err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}
	legacyUser, err := GetUserByID(sqlDB, u.ID)
	if err != nil {
		t.Fatalf("GetUserByID legacy: %v", err)
	}
	if legacyUser.PlexToken != "legacy-plain-token" {
		t.Fatalf("legacy PlexToken = %q, want legacy-plain-token", legacyUser.PlexToken)
	}
}
