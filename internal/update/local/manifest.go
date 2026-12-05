// Package local installs signed updates of the local Mesh daemon.
package local

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/shaul/mesh/internal/release"
)

const (
	Project       = "ShaulLavo/mesh"
	ManifestName  = "mesh-update-v2.json"
	SignatureName = "mesh-update-v2.sig"
	maxBinarySize = 128 << 20
)

const linuxPlatform = "linux"

var assetNames = map[release.Platform]string{
	{OS: "darwin", Arch: "arm64"}:      "mesh-darwin-arm64",
	{OS: linuxPlatform, Arch: "amd64"}: "mesh-linux-amd64",
	{OS: linuxPlatform, Arch: "arm64"}: "mesh-linux-arm64",
}

// Manifest binds release assets to the stable GitHub tag announced for Mesh.
type Manifest struct {
	Project string  `json:"project"`
	Tag     string  `json:"tag"`
	Assets  []Asset `json:"assets"`
}

type Asset struct {
	Platform release.Platform `json:"platform"`
	Filename string           `json:"filename"`
	Size     int64            `json:"size"`
	SHA256   string           `json:"sha256"`
}

func (m Manifest) Validate() error {
	if m.Project != Project || !isStableTag(m.Tag) || len(m.Assets) != len(assetNames) {
		return errors.New("update manifest has an invalid project, tag or platform set")
	}
	seen := make(map[release.Platform]bool, len(m.Assets))
	for _, asset := range m.Assets {
		if seen[asset.Platform] || !asset.valid() {
			return fmt.Errorf("invalid update asset for %s", asset.Platform)
		}
		seen[asset.Platform] = true
	}
	return nil
}

func (m Manifest) asset(platform release.Platform) (Asset, error) {
	for _, asset := range m.Assets {
		if asset.Platform == platform {
			return asset, nil
		}
	}
	return Asset{}, fmt.Errorf("no update asset for %s", platform)
}

func (a Asset) valid() bool {
	name, ok := assetNames[a.Platform]
	if !ok || name != a.Filename || a.Size <= 0 || a.Size > maxBinarySize {
		return false
	}
	raw, err := hex.DecodeString(a.SHA256)
	return err == nil && len(raw) == 32 && hex.EncodeToString(raw) == a.SHA256
}

func isStableTag(tag string) bool {
	if !strings.HasPrefix(tag, "v") || strings.Contains(tag, "+") {
		return false
	}
	_, err := release.CompareVersions(tag, tag)
	return err == nil
}

func verifyManifest(public ed25519.PublicKey, tag string, manifest, signature []byte) (Manifest, error) {
	if len(public) != ed25519.PublicKeySize || !ed25519.Verify(public, manifest, signature) {
		return Manifest{}, errors.New("invalid Mesh update signature")
	}
	var m Manifest
	if err := decodeJSON(manifest, &m); err != nil {
		return m, fmt.Errorf("decode signed update manifest: %w", err)
	}
	if m.Tag != tag {
		return m, fmt.Errorf("update manifest tag %q differs from release %q", m.Tag, tag)
	}
	return m, m.Validate()
}

func decodeJSON(data []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("decode JSON: %w", err)
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}
