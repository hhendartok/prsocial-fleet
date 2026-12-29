package core

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	vaultNonceSize = 12
	vaultKeySize   = 32
)

// Vault provides authenticated AES-256-GCM encryption for cookies, proxies, and API tokens.
type Vault struct {
	aead       cipher.AEAD
	keyVersion int
}

// ParseMasterKey accepts a 32-byte key encoded as 64-char hex or base64 (standard/raw).
func ParseMasterKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("VAULT_MASTER_KEY is empty")
	}
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == vaultKeySize {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == vaultKeySize {
			return b, nil
		}
	}
	return nil, fmt.Errorf("VAULT_MASTER_KEY must decode to exactly %d bytes (64 hex chars or base64)", vaultKeySize)
}

// NewVault constructs an AES-256-GCM Vault from a 32-byte key.
func NewVault(key []byte, keyVersion int) (*Vault, error) {
	if len(key) != vaultKeySize {
		return nil, fmt.Errorf("invalid vault key length %d, expected %d", len(key), vaultKeySize)
	}
	if keyVersion <= 0 {
		keyVersion = 1
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("aes cipher init: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("gcm init: %w", err)
	}
	return &Vault{aead: aead, keyVersion: keyVersion}, nil
}

// KeyVersion returns the active encryption key version.
func (v *Vault) KeyVersion() int {
	return v.keyVersion
}

// EncryptBytes encrypts plaintext with a fresh random 96-bit nonce: output = nonce || ciphertext || tag.
func (v *Vault) EncryptBytes(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, vaultNonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	return v.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// DecryptBytes decrypts a blob produced by EncryptBytes.
func (v *Vault) DecryptBytes(blob []byte) ([]byte, error) {
	if len(blob) < vaultNonceSize+v.aead.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	nonce := blob[:vaultNonceSize]
	ciphertext := blob[vaultNonceSize:]
	plain, err := v.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, errors.New("decryption failed (wrong key or tampered ciphertext)")
	}
	return plain, nil
}

// EncryptString encrypts UTF-8 text and encodes the binary result as base64.
func (v *Vault) EncryptString(plaintext string) (string, error) {
	b, err := v.EncryptBytes([]byte(plaintext))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// DecryptString decodes a base64 AES-256-GCM string back to plaintext.
func (v *Vault) DecryptString(encoded string) (string, error) {
	if strings.TrimSpace(encoded) == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("decode base64 ciphertext: %w", err)
	}
	plain, err := v.DecryptBytes(raw)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
