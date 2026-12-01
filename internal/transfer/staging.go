package transfer

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
)

var (
	ErrSizeLimit      = errors.New("transfer: size exceeds limit")
	ErrOffsetMismatch = errors.New("transfer: unexpected chunk offset")
	ErrEmptyChunk     = errors.New("transfer: empty chunk")
	ErrInvalidDigest  = errors.New("transfer: invalid digest")
	ErrDigestMismatch = errors.New("transfer: digest mismatch")
)

// ChunkPolicy defines bounds for sequential chunk writes into a staged file.
// MaxBytes <= 0 disables the total size cap.
type ChunkPolicy struct {
	MaxBytes   int64
	AllowEmpty bool
}

// ValidateChunk checks a sequential chunk against offset, ChunkSize, overflow,
// and optional MaxBytes limits.
func ValidateChunk(offset, expectedOffset int64, size int, policy ChunkPolicy) error {
	if offset < 0 || expectedOffset < 0 {
		return fmt.Errorf("%w: negative offset %d", ErrOffsetMismatch, offset)
	}
	if size < 0 || size > ChunkSize {
		return ErrChunkTooLarge
	}
	if size == 0 && !policy.AllowEmpty {
		return ErrEmptyChunk
	}
	if int64(size) > math.MaxInt64-offset {
		return ErrOffsetOverflow
	}
	if policy.MaxBytes > 0 && offset+int64(size) > policy.MaxBytes {
		return ErrSizeLimit
	}
	if offset != expectedOffset {
		return fmt.Errorf("%w: got %d, want %d", ErrOffsetMismatch, offset, expectedOffset)
	}
	return nil
}

// StageChunkAt validates and writes one sequential chunk at offset into file,
// returning the updated offset.
func StageChunkAt(file *os.File, offset, expectedOffset int64, data []byte, policy ChunkPolicy) (int64, error) {
	if file == nil {
		return expectedOffset, errors.New("transfer: nil staging file")
	}
	if err := ValidateChunk(offset, expectedOffset, len(data), policy); err != nil {
		return expectedOffset, err
	}
	return writeChunkAt(file, offset, expectedOffset, data)
}

// StageFileChunk validates one sequential chunk before opening path for writing
// at offset, returning the updated offset.
func StageFileChunk(path string, offset, expectedOffset int64, data []byte, policy ChunkPolicy) (int64, error) {
	if err := ValidateChunk(offset, expectedOffset, len(data), policy); err != nil {
		return expectedOffset, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0o600) //nolint:gosec // Caller supplies an already-validated local staging path.
	if err != nil {
		return expectedOffset, fmt.Errorf("transfer: open staging file: %w", err)
	}
	next, writeErr := writeChunkAt(file, offset, expectedOffset, data)
	closeErr := file.Close()
	if writeErr != nil {
		return expectedOffset, writeErr
	}
	if closeErr != nil {
		return expectedOffset, fmt.Errorf("transfer: close staging file: %w", closeErr)
	}
	return next, nil
}

func writeChunkAt(file *os.File, offset, expectedOffset int64, data []byte) (int64, error) {
	n, err := file.WriteAt(data, offset)
	if err != nil {
		return expectedOffset, fmt.Errorf("transfer: stage chunk at %d: %w", offset, err)
	}
	if n != len(data) {
		return expectedOffset, io.ErrShortWrite
	}
	return offset + int64(n), nil
}

// ReadFileChunk reads up to ChunkSize bytes from file starting at offset.
// Done is true when EOF is reached or fewer than ChunkSize bytes remain.
func ReadFileChunk(file *os.File, offset int64) (Chunk, error) {
	if file == nil {
		return Chunk{}, errors.New("transfer: nil download file")
	}
	if offset < 0 {
		return Chunk{}, fmt.Errorf("%w: negative offset %d", ErrOffsetMismatch, offset)
	}
	buf := make([]byte, ChunkSize)
	n, err := file.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return Chunk{}, fmt.Errorf("transfer: read chunk at %d: %w", offset, err)
	}
	return Chunk{Data: buf[:n], Done: errors.Is(err, io.EOF) || n < ChunkSize}, nil
}

// VerifyFileDigest rewinds file, verifies its optional maxBytes cap (when > 0)
// and SHA-256 digest in constant time without buffering the archive, and
// rewinds back to offset 0 on success.
func VerifyFileDigest(ctx context.Context, file *os.File, expectedHex string, maxBytes int64) error {
	if file == nil {
		return errors.New("transfer: nil archive file")
	}
	if !validDigest(expectedHex) {
		return ErrInvalidDigest
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := checkFileSizeLimit(file, maxBytes); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("transfer: rewind archive: %w", err)
	}
	hash := sha256.New()
	written, err := io.Copy(hash, boundedArchiveReader(ctx, file, maxBytes))
	if err != nil {
		return fmt.Errorf("transfer: hash archive: %w", err)
	}
	if maxBytes > 0 && written > maxBytes {
		return ErrSizeLimit
	}
	expected, _ := hex.DecodeString(expectedHex)
	if subtle.ConstantTimeCompare(hash.Sum(nil), expected) != 1 {
		return ErrDigestMismatch
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("transfer: rewind archive after verify: %w", err)
	}
	return nil
}

func checkFileSizeLimit(file *os.File, maxBytes int64) error {
	if maxBytes <= 0 {
		return nil
	}
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("transfer: stat archive: %w", err)
	}
	if info.Size() > maxBytes {
		return ErrSizeLimit
	}
	return nil
}

func boundedArchiveReader(ctx context.Context, file *os.File, maxBytes int64) io.Reader {
	reader := io.Reader(contextReader{ctx: ctx, reader: file})
	if maxBytes > 0 && maxBytes < math.MaxInt64 {
		return io.LimitReader(reader, maxBytes+1)
	}
	return reader
}

// VerifyPathDigest opens path and verifies its optional maxBytes cap and
// SHA-256 digest using VerifyFileDigest.
func VerifyPathDigest(ctx context.Context, path, expectedHex string, maxBytes int64) error {
	file, err := os.Open(path) //nolint:gosec // Caller supplies an already-validated local staging path.
	if err != nil {
		return fmt.Errorf("transfer: open archive: %w", err)
	}
	defer func() { _ = file.Close() }()
	return VerifyFileDigest(ctx, file, expectedHex, maxBytes)
}

// PublishNewFile stages bytes into a private temporary file in dest's
// directory, invokes write to populate and validate it, syncs and closes it,
// and publishes it atomically via os.Link without overwriting an existing file.
// Any error or interruption removes the temporary file.
func PublishNewFile(dest, pattern string, write func(*os.File) error) error {
	if write == nil {
		return errors.New("transfer: nil publish writer")
	}
	absolute, err := filepath.Abs(dest)
	if err != nil {
		return fmt.Errorf("transfer: resolve destination %s: %w", dest, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(absolute), pattern)
	if err != nil {
		return fmt.Errorf("transfer: create staging file: %w", err)
	}
	tmpName := tmp.Name()
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpName)
	}()
	if err := write(tmp); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("transfer: sync staging file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return fmt.Errorf("transfer: close staging file: %w", err)
	}
	closed = true
	if err := os.Link(tmpName, absolute); err != nil {
		return fmt.Errorf("transfer: publish %s: %w", dest, err)
	}
	return nil
}
