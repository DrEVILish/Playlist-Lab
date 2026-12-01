package db

import (
	"log/slog"
	"strings"
	"sync"

	"github.com/drevilish/playlist-lab/internal/crypto"
)

const encryptedSecretPrefix = "enc:v1:"

var (
	encryptionKeyMu sync.RWMutex
	encryptionKey   string
)

// SetEncryptionKey configures the key used to encrypt sensitive tokens and API
// keys stored in SQLite. Pass "" to disable encryption (the default in tests).
func SetEncryptionKey(secret string) {
	encryptionKeyMu.Lock()
	encryptionKey = secret
	encryptionKeyMu.Unlock()
}

func currentEncryptionKey() string {
	encryptionKeyMu.RLock()
	defer encryptionKeyMu.RUnlock()
	return encryptionKey
}

func encryptSecret(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	key := currentEncryptionKey()
	if key == "" {
		return plaintext, nil
	}
	enc, err := crypto.Encrypt(plaintext, key)
	if err != nil {
		return "", err
	}
	return encryptedSecretPrefix + enc, nil
}

func decryptSecret(stored string) string {
	if !strings.HasPrefix(stored, encryptedSecretPrefix) {
		return stored
	}
	key := currentEncryptionKey()
	if key == "" {
		return stored
	}
	plain, err := crypto.Decrypt(strings.TrimPrefix(stored, encryptedSecretPrefix), key)
	if err != nil {
		slog.Warn("failed to decrypt stored secret", "error", err)
		return ""
	}
	return plain
}

func isSecretAdminConfigKey(key string) bool {
	switch key {
	case "deemix_arl", "lidarr_api_key", "youtube_client_secret", "tmdb_api_key", "tvdb_api_key", "trakt_api_key":
		return true
	default:
		return false
	}
}
