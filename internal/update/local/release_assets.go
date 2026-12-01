package local

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/shaul/mesh/internal/release"
)

// PrepareAssets extracts only the executable from each tested archive. The
// owner signs the generated manifest's exact bytes offline.
func PrepareAssets(ctx context.Context, tag, archives, output string) error {
	if !isStableTag(tag) {
		return errors.New("update assets require a stable version tag")
	}
	if err := os.Mkdir(output, 0700); err != nil {
		return fmt.Errorf("create update assets directory: %w", err)
	}
	if err := prepareAssets(ctx, tag, archives, output); err != nil {
		return errors.Join(err, os.RemoveAll(output))
	}
	return nil
}

func prepareAssets(ctx context.Context, tag, archives, output string) error {
	manifest := Manifest{Project: Project, Tag: tag}
	for _, platform := range sortedPlatforms() {
		name := assetNames[platform]
		f, err := os.OpenFile(filepath.Join(output, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600) //nolint:gosec // name is a fixed asset basename and output is a new local directory
		if err != nil {
			return fmt.Errorf("create release executable: %w", err)
		}
		executable, readErr := readArchive(ctx, archives, platform, f)
		if err := errors.Join(readErr, f.Close()); err != nil {
			return fmt.Errorf("extract %s for signing: %w", name, err)
		}
		manifest.Assets = append(manifest.Assets, Asset{platform, name, executable.Size, executable.SHA256})
	}
	if err := manifest.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode update manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(output, ManifestName), append(data, '\n'), 0600); err != nil {
		return fmt.Errorf("write update manifest: %w", err)
	}
	return nil
}

// VerifyAssets checks the signature and compares each signed raw executable
// against the exact archive that passed the release tests.
func VerifyAssets(ctx context.Context, public ed25519.PublicKey, tag, archives, assets string) error {
	manifest, err := readAssetFile(assets, ManifestName, maxManifestSize)
	if err != nil {
		return err
	}
	signature, err := readAssetFile(assets, SignatureName, ed25519.SignatureSize)
	if err != nil {
		return err
	}
	verified, err := verifyManifest(public, tag, manifest, signature)
	if err != nil {
		return err
	}
	for _, asset := range verified.Assets {
		if err := verifyAsset(ctx, asset, archives, assets); err != nil {
			return err
		}
	}
	return nil
}

func verifyAsset(ctx context.Context, asset Asset, archives, assets string) error {
	archive, err := readArchive(ctx, archives, asset.Platform, io.Discard)
	if err != nil {
		return err
	}
	if archive.Size != asset.Size || archive.SHA256 != asset.SHA256 {
		return fmt.Errorf("signed %s differs from its tested archive", asset.Filename)
	}
	f, err := os.Open(filepath.Join(assets, asset.Filename)) //nolint:gosec // the signed manifest was validated against fixed asset basenames
	if err != nil {
		return fmt.Errorf("open signed release asset: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := checkAssetBytes(io.Discard, f, asset); err != nil {
		return fmt.Errorf("verify signed %s: %w", asset.Filename, err)
	}
	return nil
}

func readAssetFile(directory, name string, limit int64) ([]byte, error) {
	f, err := os.Open(filepath.Join(directory, name)) //nolint:gosec // name is a fixed manifest or signature basename
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	return readAtMost(f, limit)
}

func readArchive(ctx context.Context, directory string, platform release.Platform, output io.Writer) (release.Executable, error) {
	f, err := os.Open(filepath.Join(directory, release.ArchiveName(platform, release.PublishedArchive))) //nolint:gosec // archive basenames come from the supported release platforms
	if err != nil {
		return release.Executable{}, fmt.Errorf("open tested %s archive: %w", platform, err)
	}
	executable, readErr := release.ReadExecutable(ctx, f, release.PublishedArchive, output)
	return executable, errors.Join(readErr, f.Close())
}

func sortedPlatforms() []release.Platform {
	platforms := make([]release.Platform, 0, len(assetNames))
	for platform := range assetNames {
		platforms = append(platforms, platform)
	}
	slices.SortFunc(platforms, func(a, b release.Platform) int { return cmp.Compare(assetNames[a], assetNames[b]) })
	return platforms
}
