package local

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/release"
)

func TestReleaseAssetsBindSignatureToTestedArchives(t *testing.T) {
	archives := t.TempDir()
	assets := filepath.Join(t.TempDir(), "signed")
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, platform := range sortedPlatforms() {
		writeArchive(t, archives, platform, "tested "+platform.String())
	}
	if err := PrepareAssets(t.Context(), nextTag, archives, assets); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(assets, ManifestName)) //nolint:gosec // the fixture owns the temporary asset directory
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assets, SignatureName), ed25519.Sign(private, manifest), 0600); err != nil { //nolint:gosec // the fixture owns the temporary asset directory
		t.Fatal(err)
	}
	if err := VerifyAssets(t.Context(), public, nextTag, archives, assets); err != nil {
		t.Fatalf("verify exact release inputs: %v", err)
	}
	linux := release.Platform{OS: "linux", Arch: "amd64"}
	writeArchive(t, archives, linux, "other binary")
	if err := VerifyAssets(t.Context(), public, nextTag, archives, assets); err == nil || !strings.Contains(err.Error(), "differs from its tested archive") {
		t.Fatalf("verify with a replaced candidate archive: %v", err)
	}
}

func writeArchive(t *testing.T, directory string, platform release.Platform, binary string) {
	t.Helper()
	f, err := os.Create(filepath.Join(directory, release.ArchiveName(platform, release.PublishedArchive))) //nolint:gosec // the fixture writes a fixed basename in its temporary archive directory
	if err != nil {
		t.Fatal(err)
	}
	g := gzip.NewWriter(f)
	archive := tar.NewWriter(g)
	err = archive.WriteHeader(&tar.Header{Name: "mesh", Typeflag: tar.TypeReg, Size: int64(len(binary))})
	if err == nil {
		_, err = archive.Write([]byte(binary))
	}
	if err := errors.Join(err, archive.Close(), g.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
}
