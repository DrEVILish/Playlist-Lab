package main

import (
	"path/filepath"
	"testing"

	"github.com/drevilish/playlist-lab/internal/crypto"
	"github.com/drevilish/playlist-lab/internal/db"
)

func TestReencryptLegacySpotifyCredentials(t *testing.T) {
	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer sqlDB.Close()

	u, err := db.CreateUser(sqlDB, "plex-1", "alice", "tok", "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	legacyID, err := crypto.Encrypt("my-client-id", legacyDefaultSessionSecret)
	if err != nil {
		t.Fatalf("Encrypt legacy client id: %v", err)
	}
	legacySecret, err := crypto.Encrypt("my-client-secret", legacyDefaultSessionSecret)
	if err != nil {
		t.Fatalf("Encrypt legacy client secret: %v", err)
	}
	if err := db.SaveSpotifyCredentials(sqlDB, u.ID, legacyID, legacySecret); err != nil {
		t.Fatalf("SaveSpotifyCredentials: %v", err)
	}

	const newSecret = "rotated-production-secret-12345"
	reencryptLegacySpotifyCredentials(sqlDB, newSecret)

	creds, err := db.GetSpotifyCredentials(sqlDB, u.ID)
	if err != nil || creds == nil {
		t.Fatalf("GetSpotifyCredentials: %v", err)
	}
	gotID, err := crypto.Decrypt(creds.ClientID, newSecret)
	if err != nil || gotID != "my-client-id" {
		t.Fatalf("ClientID after re-encrypt = (%q, %v), want %q", gotID, err, "my-client-id")
	}
	gotSecret, err := crypto.Decrypt(creds.ClientSecret, newSecret)
	if err != nil || gotSecret != "my-client-secret" {
		t.Fatalf("ClientSecret after re-encrypt = (%q, %v), want %q", gotSecret, err, "my-client-secret")
	}
}
