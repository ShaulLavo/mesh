package transfer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadonlyDirectoryAndExistingDirectoryParent(t *testing.T) {
	source := t.TempDir()
	readonly := filepath.Join(source, "readonly")
	if err := os.Mkdir(readonly, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(readonly, "index0.txt"), []byte("readonly contents"), 0640); err != nil { //nolint:gosec // Fixture permissions verify that copy preserves ordinary and executable modes.
		t.Fatal(err)
	}
	if err := os.Chmod(readonly, 0555); err != nil { //nolint:gosec // Directory permission fixtures exercise read-only source and destination parents.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readonly, 0700) }) //nolint:gosec // Directory permission fixtures exercise read-only source and destination parents.
	parent := t.TempDir()
	destination := filepath.Join(parent, "destination")
	if err := os.Mkdir(destination, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0555); err != nil { //nolint:gosec // Directory permission fixtures exercise read-only source and destination parents.
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(parent, 0700)                                                        //nolint:gosec // Directory permission fixtures exercise read-only source and destination parents.
		_ = os.Chmod(filepath.Join(destination, filepath.Base(source), "readonly"), 0700) //nolint:gosec // Directory permission fixtures exercise read-only source and destination parents.
	})
	info := receivePacked(t, source, destination)
	target := filepath.Join(destination, info.Name)
	if data, err := os.ReadFile(filepath.Join(target, "readonly", "index0.txt")); err != nil || string(data) != "readonly contents" { //nolint:gosec // Read the test-owned copied fixture to verify read-only directory handling.
		t.Fatalf("readonly copy = %q, %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(target, "preserved"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(target, "readonly"), 0700); err != nil { //nolint:gosec // Directory permission fixtures exercise read-only source and destination parents.
		t.Fatal(err)
	}
	receivePacked(t, source, destination)
	if _, err := os.Stat(filepath.Join(target, "preserved")); err != nil {
		t.Fatal(err)
	}
	assertNoTransferTemporaries(t, destination)
}

func TestPackReceiveLargeBinary(t *testing.T) {
	root := t.TempDir()
	source, err := os.Create(filepath.Join(root, "binary")) //nolint:gosec // The binary fixture and destination are inside this test-owned temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	buffer := make([]byte, 64*1024)
	state := uint32(1)
	for range 1040 {
		for index := range buffer {
			state ^= state << 13
			state ^= state >> 17
			state ^= state << 5
			buffer[index] = byte(state & 0xff)
		}
		if _, err := io.MultiWriter(source, hash).Write(buffer); err != nil {
			t.Fatal(err)
		}
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	archive, err := os.CreateTemp(root, "large-archive-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archive.Close() }()
	info, err := Pack(context.Background(), source.Name(), archive)
	if err != nil {
		t.Fatal(err)
	}
	archiveInfo, err := archive.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if archiveInfo.Size() <= 64*1024*1024 {
		t.Fatalf("large binary compressed to %d bytes; fixture must exercise archives above 64 MiB", archiveInfo.Size())
	}
	destination := filepath.Join(root, "received")
	if err := Receive(context.Background(), archive, info, destination); err != nil {
		t.Fatal(err)
	}
	result, err := os.Open(destination) //nolint:gosec // The binary fixture and destination are inside this test-owned temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.Close() }()
	resultHash := sha256.New()
	if _, err := io.Copy(resultHash, result); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(hash.Sum(nil), resultHash.Sum(nil)) {
		t.Fatal("large binary bytes changed")
	}
	assertNoTransferTemporaries(t, root)
}

type cancelAfterChecks struct {
	context.Context
	remaining int
}

func (c *cancelAfterChecks) Err() error {
	c.remaining--
	if c.remaining <= 0 {
		return context.Canceled
	}
	return nil
}

func TestPackAndReceiveCancellationLeavesNoDestination(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.WriteFile(source, bytes.Repeat([]byte("content"), 1024*1024), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := &cancelAfterChecks{Context: context.Background(), remaining: 5}
	if _, err := Pack(ctx, source, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pack cancellation = %v", err)
	}
	archive, info := packedFile(t, source)
	defer func() { _ = archive.Close() }()
	ctx = &cancelAfterChecks{Context: context.Background(), remaining: 8}
	destination := filepath.Join(root, "destination")
	if err := Receive(ctx, archive, info, destination); !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive cancellation = %v", err)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancellation published destination: %v", err)
	}
	assertNoTransferTemporaries(t, root)
}

func TestReceiveRejectsMalformedArchivesBeforeChangingDestination(t *testing.T) {
	for _, name := range []string{"../escape", "/absolute", `a\escape`, "nested/../escape", "ordinary"} {
		t.Run(strings.ReplaceAll(name, "/", "_"), func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "target")
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(target, "preserved"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			kind := byte(tar.TypeReg)
			if name == "ordinary" {
				kind = tar.TypeSymlink
			}
			archive, info := rawArchive(t, []archiveTestEntry{{name: ".", kind: tar.TypeDir}, {name: "okay", kind: tar.TypeReg, data: "valid"}, {name: name, kind: kind, data: "invalid"}})
			defer func() { _ = archive.Close() }()
			if err := Receive(context.Background(), archive, info, root); err == nil {
				t.Fatal("accepted malformed archive")
			}
			if _, err := os.Stat(filepath.Join(target, "okay")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("published partial tree: %v", err)
			}
			assertNoTransferTemporaries(t, root)
		})
	}
}

func TestReceiveRejectsGzipChecksumBeforePublishing(t *testing.T) {
	archive, info := rawArchive(t, []archiveTestEntry{{name: ".", kind: tar.TypeReg, data: "payload"}})
	defer func() { _ = archive.Close() }()
	data, err := os.ReadFile(archive.Name())
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-8] ^= 0xff
	if err := archive.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(data); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	info.Directory = false
	info.Digest = hex.EncodeToString(digest[:])
	root := t.TempDir()
	if err := Receive(context.Background(), archive, info, filepath.Join(root, "target")); err == nil {
		t.Fatal("accepted damaged gzip checksum")
	}
	assertNoTransferTemporaries(t, root)
	if _, err := os.Stat(filepath.Join(root, "target")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published damaged archive: %v", err)
	}
}

type archiveTestEntry struct {
	name string
	kind byte
	data string
}

func rawArchive(t *testing.T, entries []archiveTestEntry) (*os.File, Info) {
	t.Helper()
	var data bytes.Buffer
	compressed := gzip.NewWriter(&data)
	writer := tar.NewWriter(compressed)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Typeflag: entry.kind, Mode: 0750}
		if entry.kind == tar.TypeReg {
			header.Size = int64(len(entry.data))
		}
		if entry.kind == tar.TypeSymlink {
			header.Linkname = "../outside"
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if entry.kind != tar.TypeReg {
			continue
		}
		if _, err := writer.Write([]byte(entry.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := os.CreateTemp(t.TempDir(), "archive-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(data.Bytes()); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data.Bytes())
	return file, Info{Name: "target", Directory: true, Digest: hex.EncodeToString(digest[:])}
}

func assertNoTransferTemporaries(t *testing.T, directory string) {
	t.Helper()
	err := filepath.WalkDir(directory, func(path string, _ fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(filepath.Base(path), ".mesh-copy-") {
			t.Errorf("transfer temporary remains: %s", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func packedFile(t *testing.T, source string) (*os.File, Info) {
	t.Helper()
	var data bytes.Buffer
	info, err := Pack(context.Background(), source, &data)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := os.CreateTemp(t.TempDir(), "archive-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(data.Bytes()); err != nil {
		t.Fatal(err)
	}
	return archive, info
}

func receivePacked(t *testing.T, source, destination string) Info {
	t.Helper()
	archive, info := packedFile(t, source)
	defer func() { _ = archive.Close() }()
	if err := Receive(context.Background(), archive, info, destination); err != nil {
		t.Fatal(err)
	}
	return info
}

func TestPackReceiveDirectoryPreservesFilesModesAndMerge(t *testing.T) {
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "empty"), 0755); err != nil { //nolint:gosec // Fixture directory permissions must survive the copy.
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, ".git"), 0755); err != nil { //nolint:gosec // Fixture directory permissions must survive the copy.
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, ".git", "config"), []byte("git"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "payload"), []byte("payload"), 0640); err != nil { //nolint:gosec // Fixture permissions verify that copy preserves ordinary and executable modes.
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "run"), []byte("run"), 0751); err != nil { //nolint:gosec // Fixture permissions verify that copy preserves ordinary and executable modes.
		t.Fatal(err)
	}
	destination := t.TempDir()
	info := receivePacked(t, source, destination)
	target := filepath.Join(destination, info.Name)
	for _, name := range []string{"empty", ".git/config", "payload"} {
		if _, err := os.Stat(filepath.Join(target, name)); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	runInfo, err := os.Stat(filepath.Join(target, "run"))
	if err != nil {
		t.Fatal(err)
	}
	if runInfo.Mode().Perm() != 0751 {
		t.Fatalf("run mode = %v", runInfo.Mode().Perm())
	}
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	receivePacked(t, source, destination)
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Fatalf("merge removed existing file: %v", err)
	}
}

// A directory merge can stop halfway. Files it already replaced must be usable.
func TestInterruptedDirectoryMergeKeepsFileModes(t *testing.T) {
	source := filepath.Join(t.TempDir(), "tree")
	files := map[string]fs.FileMode{"a-config": 0644, "a-run": 0755, "z-later": 0644}
	writeModeTree(t, source, "new", files)
	archive, info := packedFile(t, source)
	defer func() { _ = archive.Close() }()
	destination := t.TempDir()
	target := filepath.Join(destination, "tree")
	writeModeTree(t, target, "old", files)
	ctx := &cancelAtFile{Context: context.Background(), path: filepath.Join(target, "a-run"), want: "new"}
	if err := Receive(ctx, archive, info, destination); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted merge = %v", err)
	}
	for name, want := range map[string]string{"a-config": "new", "a-run": "new", "z-later": "old"} {
		assertFile(t, filepath.Join(target, name), want, files[name])
	}
	assertNoTransferTemporaries(t, destination)
}

// Some filesystems list a name in another form than the archive had it, so the
// merge can meet a file without a listed mode.
func TestMergeKeepsFileWithoutListedModeUsable(t *testing.T) {
	stage, destination := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, "file"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := mergeTree(context.Background(), root, stage, ".", nil); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(destination, "file"), "new", 0600)
}

// A temporary file has its final mode before the rename. In a private
// directory it must not appear where others can open it.
func TestMergeKeepsTemporaryFileInTargetDirectory(t *testing.T) {
	destination, watch, err := mergePrivateFile(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(watch.seen) != 1 || !watch.seen["private"] {
		t.Fatalf("temporary files appeared in %v, want only private", watch.seen)
	}
	assertNoTransferTemporaries(t, destination)
}

func TestInterruptedMergeRemovesTemporaryFileInSubdirectory(t *testing.T) {
	destination, watch, err := mergePrivateFile(t, context.Canceled)
	if !errors.Is(err, context.Canceled) || !watch.seen["private"] {
		t.Fatalf("merge = %v with temporary files in %v, want a cancel with one in private", err, watch.seen)
	}
	assertNoTransferTemporaries(t, destination)
}

// mergePrivateFile merges a tree with the file private/file into an existing
// one. The merge gets interrupt as its context error once a temporary file exists.
func mergePrivateFile(t *testing.T, interrupt error) (string, *temporaryWatch, error) {
	t.Helper()
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(source, "private"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "private", "file"), []byte("new"), 0644); err != nil { //nolint:gosec // the directory protects this file
		t.Fatal(err)
	}
	archive, info := packedFile(t, source)
	defer func() { _ = archive.Close() }()
	destination := t.TempDir()
	target := filepath.Join(destination, "tree")
	if err := os.Mkdir(target, 0755); err != nil { //nolint:gosec // the public parent is the point of these tests
		t.Fatal(err)
	}
	watch := &temporaryWatch{Context: context.Background(), target: target, seen: make(map[string]bool), interrupt: interrupt}
	return destination, watch, Receive(watch, archive, info, destination)
}

// temporaryWatch records the directories that hold a temporary file while the
// merge copies.
type temporaryWatch struct {
	context.Context
	target    string
	seen      map[string]bool
	interrupt error
}

func (c *temporaryWatch) Err() error {
	for _, directory := range []string{".", "private"} {
		found, _ := filepath.Glob(filepath.Join(c.target, directory, ".mesh-copy-file-*"))
		if len(found) > 0 {
			c.seen[directory] = true
		}
	}
	if len(c.seen) > 0 {
		return c.interrupt
	}
	return nil
}

// cancelAtFile cancels as soon as the file at path has the wanted contents.
type cancelAtFile struct {
	context.Context
	path, want string
}

func (c *cancelAtFile) Err() error {
	if data, err := os.ReadFile(c.path); err == nil && string(data) == c.want {
		return context.Canceled
	}
	return nil
}

func writeModeTree(t *testing.T, directory, contents string, files map[string]fs.FileMode) {
	t.Helper()
	if err := os.Mkdir(directory, 0750); err != nil {
		t.Fatal(err)
	}
	for name, mode := range files {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func assertFile(t *testing.T, path, want string, mode fs.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // fixture path
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want || info.Mode().Perm() != mode {
		t.Errorf("%s = %q with mode %v, want %q with mode %v", filepath.Base(path), data, info.Mode().Perm(), want, mode)
	}
}

func TestReceiveFileUsesCpDestinationRulesAndAtomicOverwrite(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "value.txt")
	if err := os.WriteFile(source, []byte("new"), 0750); err != nil { //nolint:gosec // Fixture permissions verify that copy preserves ordinary and executable modes.
		t.Fatal(err)
	}
	destination := filepath.Join(root, "destination")
	if err := os.Mkdir(destination, 0700); err != nil {
		t.Fatal(err)
	}
	receivePacked(t, source, destination)
	if data, err := os.ReadFile(filepath.Join(destination, "value.txt")); err != nil || string(data) != "new" { //nolint:gosec // Read the test-owned destination to verify cp placement and replacement.
		t.Fatalf("destination file = %q, %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(destination, "value.txt"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	receivePacked(t, source, destination)
	if data, err := os.ReadFile(filepath.Join(destination, "value.txt")); err != nil || string(data) != "new" { //nolint:gosec // Read the test-owned destination to verify cp placement and replacement.
		t.Fatalf("overwritten file = %q, %v", data, err)
	}
	exact := filepath.Join(root, "renamed.txt")
	receivePacked(t, source, exact)
	if _, err := os.Stat(exact); err != nil {
		t.Fatal(err)
	}
}

func TestReceiveRejectsDigestTraversalAndDestinationSymlinks(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "file"), []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	archive, info := packedFile(t, source)
	defer func(file *os.File) { _ = file.Close() }(archive)
	info.Digest = strings.Repeat("0", sha256.Size*2)
	destination := filepath.Join(t.TempDir(), "destination")
	if err := Receive(context.Background(), archive, info, destination); err == nil {
		t.Fatal("accepted digest mismatch")
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created destination after digest failure: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	archive, info = packedFile(t, source)
	defer func() { _ = archive.Close() }()
	if err := Receive(context.Background(), archive, info, link); err == nil {
		t.Fatal("followed destination symlink")
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "outside" { //nolint:gosec // Read the test-owned sentinel to prove the destination link was refused.
		t.Fatalf("symlink target changed: %q, %v", data, err)
	}
}

func TestPackRejectsSymlinkAndSpecialSource(t *testing.T) {
	source := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := Pack(context.Background(), source, io.Discard); err == nil {
		t.Fatal("followed source symlink")
	}
}

func TestTemporaryIsUnlinked(t *testing.T) {
	destination := t.TempDir()
	file, err := Temporary(destination)
	if err != nil {
		t.Fatal(err)
	}
	name := file.Name()
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file still named: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveDigestIsCompressedBytes(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "file"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	var packed bytes.Buffer
	info, err := Pack(context.Background(), source, &packed)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(packed.Bytes())
	if info.Digest != hex.EncodeToString(hash[:]) {
		t.Fatalf("digest = %s, want compressed bytes digest", info.Digest)
	}
	gzipReader, err := gzip.NewReader(bytes.NewReader(packed.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, io.LimitReader(gzipReader, 1024*1024))
	if err != nil {
		t.Fatal(err)
	}
	_ = gzipReader.Close()
}
