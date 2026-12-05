package local

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"strings"

	"github.com/shaul/mesh/internal/release"
)

const ReleaseBaseURL = "https://github.com/" + Project + "/releases"

// InstallSource supplies a signed binary to the existing enrollment installer.
type InstallSource struct {
	BaseURL   string
	Tag       string
	PublicKey ed25519.PublicKey
	HTTP      *http.Client
}

func (s InstallSource) Fetch(ctx context.Context, platform release.Platform, destination string) error {
	if len(s.PublicKey) != ed25519.PublicKeySize {
		return errors.New("this Mesh build has no release update key; run mesh add from a release or supply a local Mesh binary")
	}
	if !isStableTag(s.Tag) {
		return errors.New("installer downloads require a stable Mesh version")
	}
	if s.HTTP == nil {
		s.HTTP = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(ctx, checkBudget)
	defer cancel()
	u := &Updater{http: s.HTTP}
	url := strings.TrimRight(s.BaseURL, "/") + "/download/" + s.Tag + "/"
	manifest, err := u.fetchManifest(ctx, s.PublicKey, s.Tag, url)
	if err != nil {
		return err
	}
	asset, err := manifest.asset(platform)
	if err != nil {
		return err
	}
	return u.stage(ctx, url+asset.Filename, destination, asset, 0700)
}
