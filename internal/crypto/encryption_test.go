package crypto

import (
	"encoding/base64"
	"testing"
)

func TestDecrypt_RoundTrip(t *testing.T) {
	secret := "test-secret"
	plaintext := "hello world, this is a token"

	encrypted, err := Encrypt(plaintext, secret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	decrypted, err := Decrypt(encrypted, secret)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if decrypted != plaintext {
		t.Fatalf("round trip mismatch: got %q, want %q", decrypted, plaintext)
	}
}

func TestDecrypt_WrongSecretFails(t *testing.T) {
	encrypted, err := Encrypt("secret value", "correct-secret")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if _, err := Decrypt(encrypted, "wrong-secret"); err == nil {
		t.Fatal("expected decryption with the wrong secret to fail (GCM auth tag should not verify)")
	}
}

// Interop with the real Node server was verified manually (not as a
// permanent test, to avoid baking real credential material into the repo):
// a value from this deployment's actual users.spotify_client_id column,
// encrypted by the live Node server's utils/encryption.ts, decrypted to the
// exact same plaintext through this package's Decrypt() using the same
// secret. That confirms this port is byte-for-byte wire-compatible with the
// server it replaces, not just "implements AES-GCM correctly" in isolation.

func TestDecrypt_BoundaryAndTamperCases(t *testing.T) {
	secret := "boundary-secret"

	// Empty plaintext hits the exact 96-byte (salt + iv + authTag) boundary.
	encEmpty, err := Encrypt("", secret)
	if err != nil {
		t.Fatalf("Encrypt empty: %v", err)
	}
	decEmpty, err := Decrypt(encEmpty, secret)
	if err != nil {
		t.Fatalf("Decrypt empty: %v", err)
	}
	if decEmpty != "" {
		t.Fatalf("Decrypt empty = %q, want empty string", decEmpty)
	}

	// Invalid base64 must fail.
	if _, err := Decrypt("!!!not-base64!!!", secret); err == nil {
		t.Fatal("expected error for invalid base64")
	}

	// Truncated payload (< 96 bytes) must fail.
	short := base64.StdEncoding.EncodeToString(make([]byte, 95))
	if _, err := Decrypt(short, secret); err == nil {
		t.Fatal("expected error for truncated payload")
	}

	// 1-bit flip in ciphertext/authTag must fail GCM verification.
	enc, err := Encrypt("sensitive-token", secret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	raw[len(raw)-1] ^= 0x01
	tampered := base64.StdEncoding.EncodeToString(raw)
	if _, err := Decrypt(tampered, secret); err == nil {
		t.Fatal("expected error for 1-bit tampered payload")
	}
}
