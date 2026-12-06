package fleetshare

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
)

const (
	bookName         = "connection-sharing.json"
	maximumBytes     = 32 << 20
	lockLimit        = 1500 * time.Millisecond
	lockPollInterval = 20 * time.Millisecond
)

type publisher func(dir, lock *os.File, contents []byte) error

type directoryKey struct{ device, inode uint64 }

type mutation struct {
	operation func(*book) error
	window    context.Context
	accepted  bool
	outcome   chan error
}

type committer struct {
	mu      sync.Mutex
	pending []*mutation
	users   int
}

var (
	committersMu sync.Mutex
	committers   = make(map[directoryKey]*committer)
)

func joinCommitter(dir *os.File) (*committer, func(), error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &stat); err != nil {
		return nil, nil, fmt.Errorf("fleet: inspect commit directory: %w", err)
	}
	key := directoryKey{device: uint64(stat.Dev), inode: uint64(stat.Ino)}
	committersMu.Lock()
	c := committers[key]
	if c == nil {
		c = &committer{}
		committers[key] = c
	}
	c.users++
	committersMu.Unlock()
	return c, func() {
		committersMu.Lock()
		defer committersMu.Unlock()
		c.users--
		if c.users == 0 {
			delete(committers, key)
		}
	}, nil
}

func (c *committer) submit(window context.Context, operation func(*book) error) *mutation {
	m := &mutation{window: window, operation: operation, outcome: make(chan error, 1)}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = append(c.pending, m)
	return m
}

func (c *committer) withdraw(m *mutation) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.accepted {
		return false
	}
	for i, pending := range c.pending {
		if pending != m {
			continue
		}
		copy(c.pending[i:], c.pending[i+1:])
		c.pending[len(c.pending)-1] = nil
		c.pending = c.pending[:len(c.pending)-1]
		break
	}
	if len(c.pending) == 0 {
		c.pending = nil
	}
	return true
}

func readState(configDir string) (book, error) {
	dir, err := openDirectory(configDir, false)
	if err != nil {
		return book{}, err
	}
	if dir == nil {
		return book{Version: 1}, nil
	}
	defer func() { _ = dir.Close() }()
	return readBook(dir)
}

func updateState(ctx context.Context, configDir string, operation func(*book) error) error {
	return updateStateWithPublisher(ctx, configDir, operation, publishBook, lockLimit)
}

func updateStateWithPublisher(ctx context.Context, configDir string, operation func(*book) error, publish publisher, limit time.Duration) error {
	dir, err := openDirectory(configDir, true)
	if err != nil || dir == nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	lock, err := openFile(dir, ".connection-sharing.lock", unix.O_RDWR|unix.O_CREAT, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	c, leave, err := joinCommitter(dir)
	if err != nil {
		return err
	}
	defer leave()
	return c.await(ctx, dir, lock, operation, publish, limit)
}

func (c *committer) await(ctx context.Context, dir, lock *os.File, operation func(*book) error, publish publisher, limit time.Duration) error {
	window, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	m := c.submit(window, operation)
	err := pollLock(window, func() (bool, error) { return c.tryCommit(dir, lock, m, publish) })
	if err != nil && c.withdraw(m) {
		return err
	}
	return <-m.outcome
}

func (c *committer) isAccepted(m *mutation) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return m.accepted
}

func (c *committer) accept(m *mutation) []*mutation {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.accepted || m.window.Err() != nil {
		return nil
	}
	m.accepted = true
	// The batch owns separate storage while pending submissions and withdrawals continue.
	batch := make([]*mutation, 0, len(c.pending))
	pending := c.pending[:0]
	for _, candidate := range c.pending {
		if candidate != m && candidate.window.Err() != nil {
			pending = append(pending, candidate)
			continue
		}
		candidate.accepted = true
		batch = append(batch, candidate)
	}
	clear(c.pending[len(pending):])
	c.pending = pending
	if len(c.pending) == 0 {
		c.pending = nil
	}
	return batch
}

func (c *committer) tryCommit(dir, lock *os.File, m *mutation, publish publisher) (bool, error) {
	if c.isAccepted(m) {
		return true, nil
	}
	locked, err := tryLock(lock)
	if !locked {
		return false, err
	}
	defer func() { _ = unix.Flock(int(lock.Fd()), unix.LOCK_UN) }()
	batch := c.accept(m)
	if batch == nil {
		return c.isAccepted(m), nil
	}
	for i, outcome := range commitBatch(dir, lock, batch, publish) {
		batch[i].operation = nil
		batch[i].outcome <- outcome
		batch[i] = nil
	}
	return true, nil
}

func commitBatch(dir, lock *os.File, batch []*mutation, publish publisher) []error {
	outcomes := make([]error, len(batch))
	state, err := readBook(dir)
	var before []byte
	if err == nil {
		before, err = encodeBook(state)
	}
	var contents []byte
	applied := false
	if err == nil {
		contents, applied, err = applyBatch(state, before, batch, outcomes)
	}
	if err == nil && applied {
		err = persistBook(dir, lock, before, contents, publish)
	}
	for i := range outcomes {
		if outcomes[i] == nil {
			outcomes[i] = err
		}
	}
	return outcomes
}

func applyBatch(state book, checkpoint []byte, batch []*mutation, outcomes []error) ([]byte, bool, error) {
	applied := false
	for i, m := range batch {
		next, contents, err := applyMutation(state, m.operation)
		if err == nil {
			state, checkpoint = next, contents
			applied = true
			continue
		}
		outcomes[i] = err
		state, err = decodeBook(checkpoint)
		if err != nil {
			return nil, false, fmt.Errorf("fleet: restore configuration after rejected change: %w", err)
		}
	}
	return checkpoint, applied, nil
}

func applyMutation(state book, operation func(*book) error) (book, []byte, error) {
	if err := operation(&state); err != nil {
		return book{}, nil, err
	}
	if err := validateBook(&state); err != nil {
		return book{}, nil, err
	}
	contents, err := encodeBook(state)
	return state, contents, err
}

func persistBook(dir, lock *os.File, before, contents []byte, publish func(*os.File, *os.File, []byte) error) error {
	digest := sha256.Sum256(contents)
	if bytes.Equal(before, contents) {
		acknowledged, err := bookAcknowledged(lock, digest[:])
		if err != nil || acknowledged {
			return err
		}
	}
	if err := publish(dir, lock, contents); err != nil {
		return err
	}
	return acknowledgeBook(lock, digest[:])
}

func bookAcknowledged(lock *os.File, digest []byte) (bool, error) {
	var contents [sha256.Size + 1]byte
	n, err := lock.ReadAt(contents[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("fleet: read publication acknowledgement: %w", err)
	}
	return bytes.Equal(contents[:n], digest), nil
}

type acknowledgementWriter interface {
	Truncate(int64) error
	WriteAt([]byte, int64) (int, error)
	Sync() error
}

func invalidateAcknowledgement(lock acknowledgementWriter) error {
	// Invalidation must survive a crash before any rename can reuse a digest
	// from an earlier publication, including failed A/B/A state cycles.
	if err := lock.Truncate(0); err != nil {
		return fmt.Errorf("fleet: invalidate publication acknowledgement: %w", err)
	}
	if err := lock.Sync(); err != nil {
		return fmt.Errorf("fleet: sync publication invalidation: %w", err)
	}
	return nil
}

func acknowledgeBook(lock acknowledgementWriter, digest []byte) error {
	// The book and its directory are durable before this write. Losing the
	// acknowledgement only causes another publication, so it needs no sync.
	if err := lock.Truncate(0); err != nil {
		return fmt.Errorf("fleet: reset publication acknowledgement: %w", err)
	}
	n, err := lock.WriteAt(digest, 0)
	if err != nil {
		return fmt.Errorf("fleet: write publication acknowledgement: %w", err)
	}
	if n != len(digest) {
		return fmt.Errorf("fleet: write publication acknowledgement: %w", io.ErrShortWrite)
	}
	return nil
}

func openDirectory(path string, create bool) (*os.File, error) {
	if path == "" {
		return nil, errors.New("fleet: configuration directory is empty")
	}
	if create {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, fmt.Errorf("fleet: create configuration directory: %w", err)
		}
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if !create && errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("fleet: open configuration directory: %w", err)
	}
	dir := os.NewFile(uintptr(fd), path)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("fleet: inspect configuration directory: %w", err)
	}
	if int64(stat.Uid) != int64(os.Geteuid()) || stat.Mode&0o022 != 0 {
		_ = dir.Close()
		return nil, errors.New("fleet: configuration directory must be owned by this user and writable only by this user")
	}
	return dir, nil
}

func openFile(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, mode)
	if err != nil {
		return nil, fmt.Errorf("fleet: open %s: %w", name, err)
	}
	file := os.NewFile(uintptr(fd), name)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("fleet: inspect %s: %w", name, err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || int64(stat.Uid) != int64(os.Geteuid()) || stat.Nlink != 1 || stat.Mode&0o077 != 0 {
		_ = file.Close()
		return nil, errors.New("fleet: configuration files must be private regular files owned by this user with one link")
	}
	return file, nil
}

func acquireLockFor(ctx context.Context, lock *os.File, limit time.Duration) error {
	window, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return pollLock(window, func() (bool, error) { return tryLock(lock) })
}

func pollLock(window context.Context, attempt func() (bool, error)) error {
	ticker := time.NewTicker(lockPollInterval)
	defer ticker.Stop()
	for {
		if err := window.Err(); err != nil {
			return fmt.Errorf("fleet: acquire configuration lock: %w", err)
		}
		done, err := attempt()
		if done || err != nil {
			return err
		}
		select {
		case <-window.Done():
		case <-ticker.C:
		}
	}
}

func tryLock(lock *os.File) (bool, error) {
	err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	return false, fmt.Errorf("fleet: lock configuration: %w", err)
}

func readBook(dir *os.File) (book, error) {
	file, err := openFile(dir, bookName, unix.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return book{Version: 1}, nil
	}
	if err != nil {
		return book{}, err
	}
	defer func() { _ = file.Close() }()
	contents, err := io.ReadAll(io.LimitReader(file, maximumBytes+1))
	if err != nil {
		return book{}, fmt.Errorf("fleet: read configuration: %w", err)
	}
	if len(contents) > maximumBytes {
		return book{}, errors.New("fleet: configuration exceeds 32 MiB")
	}
	return decodeBook(contents)
}

func decodeBook(contents []byte) (book, error) {
	if err := checkJSON(json.NewDecoder(bytes.NewReader(contents)), 0); err != nil {
		return book{}, fmt.Errorf("fleet: invalid configuration: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var state book
	if err := decoder.Decode(&state); err != nil {
		return book{}, fmt.Errorf("fleet: decode configuration: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return book{}, errors.New("fleet: configuration has trailing data")
	}
	return state, validateBook(&state)
}

func checkJSON(decoder *json.Decoder, depth int) error {
	if depth > 8 {
		return errors.New("configuration nesting exceeds limits")
	}
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("read JSON token: %w", err)
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return nil
	}
	keys := make(map[string]bool)
	for decoder.More() {
		if err := checkJSONEntry(decoder, delimiter, keys, depth); err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("close JSON value: %w", err)
	}
	return nil
}

func checkJSONEntry(decoder *json.Decoder, delimiter json.Delim, keys map[string]bool, depth int) error {
	if delimiter == '{' {
		token, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("read JSON key: %w", err)
		}
		key, ok := token.(string)
		folded := foldKey(key)
		if !ok || keys[folded] {
			return errors.New("invalid or duplicate JSON key")
		}
		keys[folded] = true
	}
	return checkJSON(decoder, depth+1)
}

func foldKey(key string) string {
	return strings.Map(foldedRune, key)
}

func foldedRune(char rune) rune {
	folded := char
	for next := unicode.SimpleFold(char); next != char; next = unicode.SimpleFold(next) {
		if next < folded {
			folded = next
		}
	}
	return folded
}

func encodeBook(state book) ([]byte, error) {
	contents, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("fleet: encode configuration: %w", err)
	}
	if len(contents) >= maximumBytes {
		return nil, errors.New("fleet: configuration exceeds 32 MiB")
	}
	return contents, nil
}

// syncPublicationFile lets tests observe barriers on the production Sync path.
var syncPublicationFile = (*os.File).Sync

type publicationAcknowledgement struct{ *os.File }

func (lock publicationAcknowledgement) Sync() error {
	if err := syncPublicationFile(lock.File); err != nil {
		return fmt.Errorf("sync publication acknowledgement: %w", err)
	}
	return nil
}

func publishBook(dir, lock *os.File, contents []byte) error {
	if err := invalidateAcknowledgement(publicationAcknowledgement{lock}); err != nil {
		return err
	}
	return publishBookWithSync(dir, contents, syncPublicationFile)
}

func publishBookWithSync(dir *os.File, contents []byte, syncFile func(*os.File) error) error {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return fmt.Errorf("fleet: generate temporary filename: %w", err)
	}
	name := ".connection-sharing-" + hex.EncodeToString(random[:]) + ".json"
	file, err := openFile(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close(); _ = unix.Unlinkat(int(dir.Fd()), name, 0) }()
	if _, err := file.Write(append(contents, '\n')); err != nil {
		return fmt.Errorf("fleet: write configuration: %w", err)
	}
	if err := syncFile(file); err != nil {
		return fmt.Errorf("fleet: sync configuration: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("fleet: close configuration: %w", err)
	}
	if err := unix.Renameat(int(dir.Fd()), name, int(dir.Fd()), bookName); err != nil {
		return fmt.Errorf("fleet: publish configuration: %w", err)
	}
	if err := syncFile(dir); err != nil {
		return fmt.Errorf("fleet: sync configuration directory: %w", err)
	}
	return nil
}
