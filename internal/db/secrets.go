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

	decryptCacheMu sync.RWMutex
	decryptCache   = map[string]string{}
)

const maxDecryptCacheEntries = 256

// SetEncryptionKey configures the key used to encrypt sensitive tokens and API
// keys stored in SQLite. Pass "" to disable encryption (the default in tests).
func SetEncryptionKey(secret string) {
	encryptionKeyMu.Lock()
	encryptionKey = secret
	encryptionKeyMu.Unlock()

	decryptCacheMu.Lock()
	clear(decryptCache)
	decryptCacheMu.Unlock()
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
	v, _ := decryptSecretChecked(stored)
	return v
}

func decryptSecretChecked(stored string) (string, bool) {
	if !strings.HasPrefix(stored, encryptedSecretPrefix) {
		return stored, true
	}
	key := currentEncryptionKey()
	if key == "" {
		slog.Warn("stored secret cannot be read: no encryption key is set")
		return "", false
	}
	decryptCacheMu.RLock()
	if plain, ok := decryptCache[stored]; ok {
		decryptCacheMu.RUnlock()
		return plain, true
	}
	decryptCacheMu.RUnlock()

	plain, err := crypto.Decrypt(strings.TrimPrefix(stored, encryptedSecretPrefix), key)
	if err != nil {
		slog.Warn("failed to decrypt stored secret", "error", err)
		return "", false
	}
	// Cache successful decrypts to avoid running 100k PBKDF2 iterations on
	// every authenticated request and /proxy/image thumbnail.
	decryptCacheMu.Lock()
	if len(decryptCache) >= maxDecryptCacheEntries {
		clear(decryptCache)
	}
	decryptCache[stored] = plain
	decryptCacheMu.Unlock()
	return plain, true
}

func isSecretAdminConfigKey(key string) bool {
	switch key {
	case "deemix_arl", "lidarr_api_key", "lidarr_integration_key", "youtube_client_secret", "tmdb_api_key", "tvdb_api_key", "trakt_api_key":
		return true
	default:
		return false
	}
}
