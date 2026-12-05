package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// UpdateKey is the base64 Ed25519 public key that verifies signed release
// manifests. The release linker sets it from the repository's published key,
// so every host trusts the key its own binary shipped with.
var UpdateKey string

// UpdateKeyFingerprint is the SHA-256 of the embedded key's raw bytes, or
// empty when this build has no usable key.
func UpdateKeyFingerprint() string {
	raw, err := ParseUpdatePublicKey(UpdateKey)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ParseUpdatePublicKey decodes the release linker's public key format.
func ParseUpdatePublicKey(value string) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(value))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("the update key must be one base64 Ed25519 public key")
	}
	return ed25519.PublicKey(key), nil
}
