package usagefeed

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/access"
	"golang.org/x/sys/unix"
)

type feedCache struct {
	dir string
	key string
}

type cachedFeed struct {
	AttemptedAt time.Time `json:"attemptedAt"`
	Failed      bool      `json:"failed"`
	Snapshot    *Snapshot `json:"snapshot"`
	Revision    uint64    `json:"revision"`
}

func newFeedCache(dir, url string) (feedCache, error) {
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return feedCache{}, fmt.Errorf("locate usage cache: %w", err)
		}
		dir = filepath.Join(base, "mesh", "usage")
	}
	sum := sha256.Sum256([]byte(url))
	return feedCache{dir: dir, key: hex.EncodeToString(sum[:])}, nil
}

func (f *Fetcher) Refresh(ctx context.Context) Result {
	if err := ctx.Err(); err != nil {
		return failedResult(cachedFeed{}, err)
	}
	entry := f.cache.read()
	if entry.fresh(f.now()) {
		return entry.result()
	}
	return f.refreshLocked(ctx, entry)
}

func (f *Fetcher) refreshLocked(ctx context.Context, last cachedFeed) Result {
	wait, cancel := context.WithTimeout(ctx, maxTimeout)
	defer cancel()
	lock, err := f.cache.lock(wait)
	if err != nil {
		if ctx.Err() != nil {
			return failedResult(last, ctx.Err())
		}
		return cacheFailure(last, err)
	}
	defer func() { _ = lock.Close() }()
	entry := f.cache.read()
	if entry.fresh(f.now()) {
		return entry.result()
	}
	snapshot, fetchErr := f.readSnapshot(ctx)
	if err := ctx.Err(); err != nil {
		return failedResult(entry, err)
	}
	next := entry
	next.AttemptedAt = f.now().UTC()
	next.Failed = fetchErr != nil
	if fetchErr == nil {
		next.Snapshot = snapshot
		next.Revision = snapshotRevision(snapshot)
	}
	if err := f.cache.write(next); err != nil {
		return cacheFailure(entry, err)
	}
	if fetchErr != nil {
		return failedResult(next, fetchErr)
	}
	return next.result()
}

func cacheFailure(entry cachedFeed, err error) Result {
	result := entry.result()
	result.CacheErr = err
	return result
}

func failedResult(entry cachedFeed, err error) Result {
	result := entry.result()
	result.Failing, result.Err = true, err
	return result
}

func (e cachedFeed) fresh(now time.Time) bool {
	return !e.AttemptedAt.IsZero() && !now.Before(e.AttemptedAt) && now.Before(e.AttemptedAt.Add(MinInterval))
}

func (e cachedFeed) result() Result {
	result := Result{Snapshot: e.Snapshot, Failing: e.Failed, Revision: e.Revision, AttemptedAt: e.AttemptedAt}
	if !e.AttemptedAt.IsZero() {
		result.NextFetchAt = e.AttemptedAt.Add(MinInterval)
	}
	if e.Failed {
		result.Err = errors.New("usage feed unavailable")
	}
	return result
}

func snapshotRevision(snapshot *Snapshot) uint64 {
	data, _ := json.Marshal(snapshot)
	sum := sha256.Sum256(data)
	return max(1, binary.BigEndian.Uint64(sum[:8]))
}

func (c feedCache) lock(ctx context.Context) (*os.File, error) {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return nil, fmt.Errorf("create usage cache: %w", err)
	}
	info, err := os.Lstat(c.dir)
	if err != nil {
		return nil, fmt.Errorf("inspect usage cache: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("usage cache directory needs to be private")
	}
	root, err := os.OpenRoot(c.dir)
	if err != nil {
		return nil, fmt.Errorf("open usage cache: %w", err)
	}
	defer func() { _ = root.Close() }()
	name := c.key + ".lock"
	flags := os.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK
	lock, err := root.OpenFile(name, flags|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		lock, err = root.OpenFile(name, flags, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("open usage cache lock: %w", err)
	}
	if err := access.WaitWriter(ctx, lock); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock usage cache: %w", err)
	}
	return lock, nil
}

func (c feedCache) read() cachedFeed {
	file, err := os.OpenFile(c.path(), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return cachedFeed{}
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return cachedFeed{}
	}
	var entry cachedFeed
	decoder := json.NewDecoder(io.LimitReader(file, 8*MaxBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entry); err != nil {
		return cachedFeed{}
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return cachedFeed{}
	}
	if entry.Snapshot != nil && validate(*entry.Snapshot) != nil {
		return cachedFeed{}
	}
	return entry
}

func (c feedCache) path() string { return filepath.Join(c.dir, c.key+".json") }

func (c feedCache) write(entry cachedFeed) error {
	file, err := os.CreateTemp(c.dir, ".usage-*")
	if err != nil {
		return fmt.Errorf("stage usage cache: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	writeErr := json.NewEncoder(file).Encode(entry)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("write usage cache: %w", err)
	}
	if err := os.Rename(file.Name(), c.path()); err != nil {
		return fmt.Errorf("commit usage cache: %w", err)
	}
	return nil
}
