package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"golang.org/x/sys/unix"
)

const cacheLimit = 4 * protocol.MaxUsageBytes

type cacheRecord struct {
	Version int              `json:"version"`
	Entries map[string]entry `json:"entries"`
}

func loadCache(path string) (map[string]entry, error) {
	if path == "" {
		return make(map[string]entry), nil
	}
	data, err := readPrivateFile(path, cacheLimit)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]entry), nil
	}
	if err != nil {
		return nil, err
	}
	var record cacheRecord
	if decodeExact(data, &record) != nil || record.Version != 1 || record.Entries == nil {
		return nil, errors.New("usage cache is invalid")
	}
	for _, entry := range record.Entries {
		if !validCacheEntry(entry) {
			return nil, errors.New("usage cache contains an invalid source record")
		}
	}
	return record.Entries, nil
}

func validCacheEntry(entry entry) bool {
	if entry.Identity == "" || !validCachedStatus(entry.Status) || entry.Accounts != nil && !validAccounts(entry.Accounts) {
		return false
	}
	if entry.Identity == SourceAntigravity {
		return validProbeEntry(entry)
	}
	return entry.Probe == nil && entry.Floor == nil && validAttemptTime(entry, minInterval)
}

func validProbeEntry(entry entry) bool {
	if entry.Probe != nil && !validProbeMarker(*entry.Probe) {
		return false
	}
	if entry.Floor == nil {
		return entry.Attempt == nil && entry.RetryAt == nil
	}
	return entry.Floor.BootID != "" && entry.Floor.Until >= probeInterval &&
		entry.RetryAt != nil && !entry.RetryAt.IsZero() &&
		(entry.Attempt == nil || !entry.Attempt.IsZero())
}

func validProbeMarker(marker probeMarker) bool {
	return marker.BootID != "" && marker.PID >= 0 && (marker.PID != 0 || marker.StartTicks == 0) &&
		(marker.State == probeUnsettled || marker.State == resultNeedsLogin)
}

func validAttemptTime(entry entry, minimum time.Duration) bool {
	return entry.Attempt != nil && entry.RetryAt != nil && !entry.Attempt.IsZero() &&
		!entry.RetryAt.Before(entry.Attempt.Add(minimum))
}

func validCachedStatus(status string) bool {
	switch status {
	case resultAvailable, "retained", resultUnavailable, resultNeedsLogin:
		return true
	default:
		return false
	}
}

func validAccounts(accounts []protocol.UsageAccount) bool {
	if err := protocol.ValidateUsageAccounts(accounts); err != nil {
		return false
	}
	data, err := json.Marshal(accounts)
	return err == nil && len(data) <= protocol.MaxUsageBytes/4
}

func readPrivateFile(path string, limit int64) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("open usage state directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(filepath.Base(path), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open usage state file: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect usage state file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("usage state file needs to be private")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read usage state file: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, errors.New("usage state file is too large")
	}
	return data, nil
}

func decodeExact(data []byte, destination any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(destination); err != nil {
		return errors.New("usage JSON is invalid")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected data after usage JSON")
	}
	return nil
}

func writeCache(path string, entries map[string]entry) error {
	data, err := json.Marshal(cacheRecord{Version: 1, Entries: entries})
	if err != nil {
		return fmt.Errorf("encode usage cache: %w", err)
	}
	if len(data) > cacheLimit {
		return errors.New("usage cache is too large")
	}
	return writeUsageFile(path, data)
}

func writeUsageFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open usage cache directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := os.CreateTemp(dir, ".usage-*")
	if err != nil {
		return fmt.Errorf("stage usage cache: %w", err)
	}
	name := filepath.Base(file.Name())
	defer func() { _ = root.Remove(name) }()
	if err := settleUsageFile(file, data); err != nil {
		return err
	}
	if err := root.Rename(name, filepath.Base(path)); err != nil {
		return fmt.Errorf("publish usage cache: %w", err)
	}
	return syncUsageDir(root)
}

func settleUsageFile(file *os.File, data []byte) error {
	_, err := file.Write(data)
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("write usage cache: %w", err)
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return fmt.Errorf("sync usage cache: %w", err)
	}
	return nil
}

func syncUsageDir(root *os.Root) error {
	handle, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open usage directory for sync: %w", err)
	}
	defer func() { _ = handle.Close() }()
	if err := handle.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) && !errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("sync usage directory: %w", err)
	}
	return nil
}
