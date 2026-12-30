package apps

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/shaul/mesh/internal/transfer"
)

func excluded(name string) bool {
	for _, p := range strings.Split(filepath.ToSlash(name), "/") {
		if p == ".git" || p == "node_modules" || p == ".env" || strings.HasPrefix(p, ".env.") || p == ".ssh" || p == ".aws" || p == ".venv" || p == ".cache" || p == "__pycache__" {
			return true
		}
	}
	return false
}
func secretName(name string) bool {
	lower := strings.ToLower(filepath.Base(name))
	return strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") || lower == "id_rsa" || lower == "id_ed25519" || lower == "credentials" || lower == "credentials.json" || lower == ".npmrc" || lower == ".netrc" || lower == ".pypirc" || lower == ".git-credentials"
}

// ErrArchiveTooLarge is what pack, upload and unpack all return for a
// compressed archive over its configured size limit, so an owner sees one limit wherever the
// archive is refused.
var ErrArchiveTooLarge = errors.New("app: source archive exceeds size limit; increase --max-size")

// errSourceTooLarge is pack's and unpack's shared refusal of the expanded
// source: the configured byte limit or maxSourceFiles files.
var errSourceTooLarge = errors.New("app: source exceeds size limit or 10000 files; increase --max-size for larger files")

const maxSourceFiles = 10000

// archiveLimit refuses the write that would take the archive past its limit.
type archiveLimit struct {
	w       io.Writer
	written int64
	limit   SizeLimit
}

func (l *archiveLimit) Write(p []byte) (int, error) {
	if !l.limit.Allows(l.written, int64(len(p))) {
		return 0, ErrArchiveTooLarge
	}
	n, err := l.w.Write(p)
	l.written += int64(n)
	if err != nil {
		return n, fmt.Errorf("app: write source archive: %w", err)
	}
	return n, nil
}

// realPath is the absolute path of an existing file without links. filepath.Abs
// takes .. from $PWD as text, which names another directory when the shell
// entered this one through a link.
func realPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve source: %w", err)
	}
	if filepath.IsAbs(resolved) {
		return resolved, nil
	}
	directory, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("find working directory: %w", err)
	}
	directory, err = filepath.EvalSymlinks(directory)
	if err != nil {
		return "", fmt.Errorf("resolve working directory: %w", err)
	}
	return filepath.Join(directory, resolved), nil
}

// Pack copies source, excluding environment files, credentials and generated dependencies.
func Pack(ctx context.Context, dir string, w io.Writer, limit SizeLimit) (string, error) {
	canonical, err := realPath(dir)
	if err != nil {
		return "", err
	}
	home, _ := os.UserHomeDir()
	home, _ = filepath.EvalSymlinks(home)
	if canonical == home || filepath.Dir(canonical) == canonical {
		return "", errors.New("app: select an app directory instead of home or filesystem root")
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	h := sha256.New()
	gz := gzip.NewWriter(&archiveLimit{w: io.MultiWriter(w, h), limit: limit})
	tw := tar.NewWriter(gz)
	var total int64
	count := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if excluded(name) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if secretName(name) {
			return fmt.Errorf("app: credential file %s; remove it from source", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("app: unsupported source file %s", name)
		}
		if info.Size() > (1<<63-1)-total {
			return errSourceTooLarge
		}
		total += info.Size()
		count++
		if limit.Exceeded(total) || count > maxSourceFiles {
			return errSourceTooLarge
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(name), Mode: int64(info.Mode().Perm()), Size: info.Size()}); err != nil {
			return err
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		return errors.Join(copyErr, closeErr)
	})
	if err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return "", err
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func unpack(ctx context.Context, archive, dir, digest string, limit SizeLimit) error {
	f, err := os.Open(archive) //nolint:gosec // Archive is the origin-owned upload path, never a visitor-supplied filename.
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := transfer.VerifyFileDigest(ctx, f, digest, limit.Bytes()); err != nil {
		if errors.Is(err, transfer.ErrSizeLimit) {
			return ErrArchiveTooLarge
		}
		if errors.Is(err, transfer.ErrDigestMismatch) || errors.Is(err, transfer.ErrInvalidDigest) {
			return errors.New("app: archive digest mismatch")
		}
		return fmt.Errorf("app: verify archive: %w", err)
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tr := tar.NewReader(gz)
	var total int64
	count := 0
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		clean := path.Clean(header.Name)
		if clean != header.Name || clean == "." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) || strings.Contains(clean, "\\") || excluded(clean) || secretName(clean) {
			return errors.New("app: unsafe archive path")
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != byte(0) {
			return errors.New("app: archive links and special files are forbidden")
		}
		if header.Size < 0 || header.Size > (1<<63-1)-total {
			return errors.New("app: unsafe archive entry size")
		}
		total += header.Size
		count++
		if limit.Exceeded(total) || count > maxSourceFiles {
			return errSourceTooLarge
		}
		if err := root.MkdirAll(path.Dir(clean), 0700); err != nil {
			return err
		}
		out, err := root.OpenFile(clean, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|fs.FileMode(header.Mode&0100))
		if err != nil {
			return err
		}
		_, err = io.CopyN(out, tr, header.Size)
		if closeErr := out.Close(); err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
	}
}
