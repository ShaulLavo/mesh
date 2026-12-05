package bootstrap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	meshrelease "github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/update/local"
)

func TestResolvePlatformBinaryRefusesImplicitReleaseFromDevelopmentBuild(t *testing.T) {
	if meshrelease.Version != "" {
		t.Skip("test requires an unstamped development build")
	}

	remoteOS := Linux
	if runtime.GOOS == "darwin" {
		remoteOS = Darwin
	}
	remoteArch := AMD64
	if runtime.GOARCH == "amd64" {
		remoteArch = ARM64
	}
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.NotFound(w, nil)
	}))
	t.Cleanup(server.Close)

	_, err := resolvePlatformBinary(context.Background(), binarySelection{
		artifactDir: t.TempDir(),
		baseURL:     server.URL + "/releases",
		httpClient:  server.Client(),
	}, Platform{OS: remoteOS, Arch: remoteArch})
	assertDiagnosticCode(t, err, DiagnosticWrongArch)
	if err == nil || !strings.Contains(err.Error(), "unversioned development build") {
		t.Fatalf("development-build fallback error = %v", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("development-build fallback made %d release requests, want 0", got)
	}
}

func TestResolvePlatformBinaryStillUsesMatchingDevelopmentExecutable(t *testing.T) {
	var localOS OS
	switch runtime.GOOS {
	case "linux":
		localOS = Linux
	case "darwin":
		localOS = Darwin
	default:
		t.Skip("test executable is not on a supported bootstrap OS")
	}
	var localArch Arch
	switch runtime.GOARCH {
	case "amd64":
		localArch = AMD64
	case "arm64":
		localArch = ARM64
	default:
		t.Skip("test executable is not on a supported bootstrap architecture")
	}

	binary, err := resolvePlatformBinary(context.Background(), binarySelection{}, Platform{OS: localOS, Arch: localArch})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(binary.cleanup)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if binary.path != executable {
		t.Fatalf("selected binary = %q, want running executable %q", binary.path, executable)
	}
}

func TestFetchReleaseBinaryVerifiesSignedAsset(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		name := "exact asset"
		if damaged {
			name = "damaged asset"
		}
		t.Run(name, func(t *testing.T) { testFetchSignedBinary(t, damaged) })
	}
}

func testFetchSignedBinary(t *testing.T, damaged bool) {
	t.Helper()
	const binary = "mesh-binary"
	const tag = "v1.2.3"
	manifest := local.Manifest{Project: local.Project, Tag: tag}
	sum := sha256.Sum256([]byte(binary))
	for _, p := range []meshrelease.Platform{{OS: "darwin", Arch: "arm64"}, {OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"}} {
		manifest.Assets = append(manifest.Assets, local.Asset{
			Platform: p, Filename: "mesh-" + p.OS + "-" + p.Arch, Size: int64(len(binary)), SHA256: hex.EncodeToString(sum[:]),
		})
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	asset := binary
	if damaged {
		asset = "mesh-tamper"
	}
	const prefix = "/releases/download/" + tag + "/"
	mux := http.NewServeMux()
	mux.HandleFunc(prefix+local.ManifestName, serveReleaseFixture(raw))
	mux.HandleFunc(prefix+local.SignatureName, serveReleaseFixture(ed25519.Sign(private, raw)))
	mux.HandleFunc(prefix+"mesh-linux-arm64", serveReleaseFixture([]byte(asset)))
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	t.Setenv("MESH_STATE_DIR", t.TempDir())
	priorKey := meshrelease.UpdateKey
	meshrelease.UpdateKey = base64.StdEncoding.EncodeToString(public)
	t.Cleanup(func() { meshrelease.UpdateKey = priorKey })
	opts, err := normalizeReleaseOptions(binarySelection{
		baseURL: server.URL + "/releases", version: tag, httpClient: server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	path, cleanup, err := fetchReleaseBinary(t.Context(), Platform{OS: Linux, Arch: ARM64}, opts)
	defer cleanup()
	if damaged {
		if err == nil || !strings.Contains(err.Error(), "differs from signed manifest") {
			t.Fatalf("damaged binary download: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path) //nolint:gosec // the downloader created this path inside the temporary fixture
	if err != nil || string(contents) != binary {
		t.Fatalf("download = %q, %v", contents, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("download permissions: %v, %v", info, err)
	}
}

func serveReleaseFixture(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }
}

func releaseArchive(t *testing.T, binary []byte) []byte {
	t.Helper()
	var output bytes.Buffer
	gzipWriter := gzip.NewWriter(&output)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: "mesh", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(tarWriter, bytes.NewReader(binary)); err != nil {
		t.Fatal(err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}
