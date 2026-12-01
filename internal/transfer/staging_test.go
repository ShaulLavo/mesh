package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type validateChunkCase struct {
	name     string
	offset   int64
	expected int64
	size     int
	policy   ChunkPolicy
	wantErr  error
}

func TestValidateChunkBoundariesAndCaps(t *testing.T) {
	cases := []validateChunkCase{
		{name: "exact chunk size", offset: 0, expected: 0, size: ChunkSize, policy: ChunkPolicy{MaxBytes: ChunkSize}},
		{name: "empty allowed", offset: 10, expected: 10, size: 0, policy: ChunkPolicy{AllowEmpty: true}},
		{name: "empty refused", offset: 0, expected: 0, size: 0, policy: ChunkPolicy{AllowEmpty: false}, wantErr: ErrEmptyChunk},
		{name: "negative offset", offset: -1, expected: 0, size: 1, wantErr: ErrOffsetMismatch},
		{name: "negative expected", offset: 0, expected: -1, size: 1, wantErr: ErrOffsetMismatch},
		{name: "oversized chunk", offset: 0, expected: 0, size: ChunkSize + 1, wantErr: ErrChunkTooLarge},
		{name: "negative size", offset: 0, expected: 0, size: -5, wantErr: ErrChunkTooLarge},
		{name: "offset overflow", offset: math.MaxInt64 - 3, expected: math.MaxInt64 - 3, size: 4, wantErr: ErrOffsetOverflow},
		{name: "exceeds max bytes", offset: 100, expected: 100, size: 11, policy: ChunkPolicy{MaxBytes: 110}, wantErr: ErrSizeLimit},
		{name: "offset mismatch", offset: 16, expected: 8, size: 4, wantErr: ErrOffsetMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertValidateChunkCase(t, tc)
		})
	}
}

func assertValidateChunkCase(t *testing.T, tc validateChunkCase) {
	t.Helper()
	err := ValidateChunk(tc.offset, tc.expected, tc.size, tc.policy)
	if !errors.Is(err, tc.wantErr) {
		t.Fatalf("ValidateChunk = %v, want %v", err, tc.wantErr)
	}
}

func TestStageChunkAtAndReadFileChunkRoundTrip(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "stage-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	payload := bytes.Repeat([]byte("mesh-stream-"), ChunkSize/12+17)
	policy := ChunkPolicy{MaxBytes: int64(len(payload)), AllowEmpty: false}
	var offset int64
	for pos := 0; pos < len(payload); pos += ChunkSize {
		end := min(pos+ChunkSize, len(payload))
		next, err := StageChunkAt(file, offset, offset, payload[pos:end], policy)
		if err != nil {
			t.Fatalf("StageChunkAt(%d): %v", offset, err)
		}
		offset = next
	}
	if offset != int64(len(payload)) {
		t.Fatalf("staged offset = %d, want %d", offset, len(payload))
	}

	// One extra byte exceeds the cap and must not mutate the file size.
	if _, err := StageChunkAt(file, offset, offset, []byte("x"), policy); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("over-cap write = %v, want %v", err, ErrSizeLimit)
	}

	// Read back via ReadFileChunk and verify boundaries and exact bytes.
	var got bytes.Buffer
	var readOffset int64
	for {
		chunk, err := ReadFileChunk(file, readOffset)
		if err != nil {
			t.Fatalf("ReadFileChunk(%d): %v", readOffset, err)
		}
		got.Write(chunk.Data)
		readOffset += int64(len(chunk.Data))
		if chunk.Done {
			break
		}
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("read back %d bytes != staged %d bytes", got.Len(), len(payload))
	}

	if _, err := ReadFileChunk(file, -1); !errors.Is(err, ErrOffsetMismatch) {
		t.Fatalf("negative ReadFileChunk = %v, want %v", err, ErrOffsetMismatch)
	}
	if _, err := ReadFileChunk(nil, 0); err == nil {
		t.Fatal("nil ReadFileChunk accepted")
	}
	if _, err := StageChunkAt(nil, 0, 0, []byte("a"), ChunkPolicy{}); err == nil {
		t.Fatal("nil StageChunkAt accepted")
	}
}

func TestReadFileChunkExactChunkMultiple(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "exact-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	data := bytes.Repeat([]byte("A"), ChunkSize)
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	first, err := ReadFileChunk(file, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Data) != ChunkSize || !bytes.Equal(first.Data, data) {
		t.Fatalf("first chunk len=%d", len(first.Data))
	}
	if !first.Done {
		second, err := ReadFileChunk(file, ChunkSize)
		if err != nil {
			t.Fatal(err)
		}
		if len(second.Data) != 0 || !second.Done {
			t.Fatalf("EOF chunk = len %d done %t", len(second.Data), second.Done)
		}
	}
}

func TestVerifyFileDigestAndCaps(t *testing.T) {
	data := bytes.Repeat([]byte("digest-payload-"), 2048)
	sum := sha256.Sum256(data)
	goodHex := hex.EncodeToString(sum[:])

	path := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	file, err := os.Open(path) //nolint:gosec // Test opens a file inside t.TempDir().
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	// Seek away from 0 first to prove VerifyFileDigest rewinds before and after.
	if _, err := file.Seek(123, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if err := VerifyFileDigest(context.Background(), file, goodHex, int64(len(data))); err != nil {
		t.Fatalf("VerifyFileDigest valid: %v", err)
	}
	pos, err := file.Seek(0, io.SeekCurrent)
	if err != nil || pos != 0 {
		t.Fatalf("position after VerifyFileDigest = %d, err=%v; want 0", pos, err)
	}

	if err := VerifyPathDigest(context.Background(), path, goodHex, int64(len(data))); err != nil {
		t.Fatalf("VerifyPathDigest valid: %v", err)
	}
	if err := VerifyFileDigest(context.Background(), file, goodHex, math.MaxInt64); err != nil {
		t.Fatalf("VerifyFileDigest at math.MaxInt64 cap: %v", err)
	}
	if err := VerifyFileDigest(context.Background(), file, goodHex, int64(len(data))-1); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("over-cap VerifyFileDigest = %v, want %v", err, ErrSizeLimit)
	}
	if err := VerifyFileDigest(context.Background(), file, strings.Repeat("0", 64), 0); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("mismatch VerifyFileDigest = %v, want %v", err, ErrDigestMismatch)
	}
	if err := VerifyFileDigest(context.Background(), file, strings.ToUpper(goodHex), 0); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("uppercase digest = %v, want %v", err, ErrInvalidDigest)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := VerifyFileDigest(cancelled, file, goodHex, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled VerifyFileDigest = %v, want context.Canceled", err)
	}
}

func TestStageFileChunkValidatesBeforeOpen(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.bin")
	if _, err := StageFileChunk(missing, 5, 0, []byte("x"), ChunkPolicy{MaxBytes: 10}); !errors.Is(err, ErrOffsetMismatch) {
		t.Fatalf("StageFileChunk invalid offset on missing file = %v, want %v", err, ErrOffsetMismatch)
	}
	path := filepath.Join(t.TempDir(), "staged.bin")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	next, err := StageFileChunk(path, 0, 0, []byte("hello"), ChunkPolicy{MaxBytes: 10, AllowEmpty: true})
	if err != nil || next != 5 {
		t.Fatalf("StageFileChunk = (%d, %v), want (5, nil)", next, err)
	}
	got, err := os.ReadFile(path) //nolint:gosec // Test reads file inside t.TempDir().
	if err != nil || !bytes.Equal(got, []byte("hello")) {
		t.Fatalf("staged bytes = %q, err=%v", got, err)
	}
}

func TestPublishNewFileAtomicAndCleanupOnError(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "published.tar.gz")

	// Callback error removes staging temp file and creates no destination.
	boom := errors.New("interrupted stream")
	err := PublishNewFile(dest, ".stage-*", func(f *os.File) error {
		_, _ = f.WriteString("partial")
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("PublishNewFile error = %v, want %v", err, boom)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed PublishNewFile left entries: %v", entries)
	}

	// Successful publish writes complete contents and leaves no staging temp file.
	err = PublishNewFile(dest, ".stage-*", func(f *os.File) error {
		if _, err := f.WriteString("complete-archive"); err != nil {
			return fmt.Errorf("write complete archive: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("PublishNewFile valid: %v", err)
	}
	got, err := os.ReadFile(dest) //nolint:gosec // Test reads destination inside t.TempDir().
	if err != nil || string(got) != "complete-archive" {
		t.Fatalf("published contents = %q, err=%v", got, err)
	}
	entries, err = os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "published.tar.gz" {
		t.Fatalf("directory after publish = %v, err=%v", entries, err)
	}

	// Second publish to same destination refuses to overwrite and cleans up staging file.
	err = PublishNewFile(dest, ".stage-*", func(f *os.File) error {
		if _, err := f.WriteString("replacement"); err != nil {
			return fmt.Errorf("write replacement: %w", err)
		}
		return nil
	})
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("overwrite PublishNewFile = %v, want %v", err, os.ErrExist)
	}
	got, err = os.ReadFile(dest) //nolint:gosec // Test reads destination inside t.TempDir().
	if err != nil || string(got) != "complete-archive" {
		t.Fatalf("existing destination mutated = %q, err=%v", got, err)
	}
	entries, err = os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("refused overwrite left temp files: %v", entries)
	}
}

func TestPublishNewFileConcurrentRaceClean(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "winner.bin")
	var wg sync.WaitGroup
	winners := make(chan byte, 8)
	for i := range byte(8) {
		wg.Add(1)
		go publishConcurrentByteWorker(t, &wg, dest, i, winners)
	}
	wg.Wait()
	close(winners)
	if len(winners) != 1 {
		t.Fatalf("concurrent PublishNewFile winners = %d, want 1", len(winners))
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("concurrent PublishNewFile left temp files: %v", entries)
	}
}

func publishConcurrentByteWorker(t *testing.T, wg *sync.WaitGroup, dest string, id byte, winners chan<- byte) {
	t.Helper()
	defer wg.Done()
	err := PublishNewFile(dest, ".race-*", func(f *os.File) error {
		return writeWorkerByte(f, id)
	})
	if err == nil {
		winners <- id
		return
	}
	if !errors.Is(err, os.ErrExist) {
		t.Errorf("worker %d unexpected error: %v", id, err)
	}
}

func writeWorkerByte(f *os.File, id byte) error {
	if _, err := f.Write([]byte{id}); err != nil {
		return fmt.Errorf("write worker %d: %w", id, err)
	}
	return nil
}
