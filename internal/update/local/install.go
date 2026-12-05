package local

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/shaul/mesh/internal/release"
)

const (
	probeBudget  = 10 * time.Second
	probeMaxSize = 8 << 10
)

func (u *Updater) install(ctx context.Context, tag, url string, asset Asset, lock *os.File) (bool, error) {
	current, err := os.Lstat(u.executable)
	if err != nil {
		return false, fmt.Errorf("inspect managed Mesh binary: %w", err)
	}
	if !current.Mode().IsRegular() {
		return false, errors.New("Mesh updater requires a regular managed executable")
	}
	installed, err := fileDigest(u.executable)
	if err != nil {
		return false, err
	}
	if installed != u.build.Digest {
		return false, errors.New("the installed Mesh binary changed; restart the Mesh daemon before updating")
	}
	stage := u.executable + ".update-candidate"
	previous := u.executable + ".update-previous"
	if err := clearStage(stage, previous); err != nil {
		return false, err
	}
	defer func() { _ = clearStage(stage, previous) }()
	if err := u.stage(ctx, url+asset.Filename, stage, asset, current.Mode().Perm()); err != nil {
		return false, err
	}
	candidate, err := probeCandidate(ctx, tag, stage, asset)
	if err != nil {
		return false, err
	}
	if candidate.WorkerProtocol != u.build.WorkerProtocol {
		return false, errors.New("Mesh update changes the worker protocol; install it manually after stopping sessions")
	}
	if candidate.StateVersion < u.build.StateVersion {
		return false, errors.New("Mesh update would downgrade the state schema")
	}
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("cancel Mesh update: %w", err)
	}
	if err := preserveExecutable(u.executable, previous); err != nil {
		return false, err
	}
	record := trialRecord{
		UpdateStatus: release.UpdateStatus{Phase: armed, Tag: tag},
		From:         image(u.build), To: image(candidate), Deadline: time.Now().Add(updateTiming().deadline),
	}
	return u.activate(ctx, lock, stage, record)
}

func preserveExecutable(executable, temporary string) error {
	if err := os.Link(executable, temporary); err != nil {
		return fmt.Errorf("preserve previous Mesh executable: %w", err)
	}
	if err := os.Rename(temporary, executable+".previous"); err != nil {
		return fmt.Errorf("publish previous Mesh executable: %w", err)
	}
	return syncParent(executable)
}

func (u *Updater) activate(ctx context.Context, lock *os.File, stage string, record trialRecord) (bool, error) {
	handoff, err := u.launch(ctx, record, lock)
	if err != nil {
		return false, err
	}
	record, err = readTrial(u.stateDir)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && !u.ready() {
		err = errBaselineUnready
	}
	if err == nil {
		err = os.Rename(stage, u.executable)
	}
	if err != nil {
		_ = handoff.Close()
		return false, fmt.Errorf("activate verified Mesh executable: %w", err)
	}
	// Keep the lifetime pipe open until the updating daemon exits. A watcher
	// must not interpret an updater paused before the rename as dead.
	u.handoff = handoff
	if err := syncParent(u.executable); err != nil {
		return true, err
	}
	record.Phase = trial
	record.Deadline = time.Now().Add(updateTiming().deadline)
	return true, writeTrial(u.stateDir, record)
}

func (u *Updater) armWatcher(ctx context.Context, r trialRecord, lock *os.File) (*os.File, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open Mesh update handoff: %w", err)
	}
	defer read.Close() //nolint:errcheck // supervisor holds the read side
	if err := writeTrial(u.stateDir, r); err != nil {
		_ = write.Close()
		return nil, errors.Join(err, clearTrial(u.stateDir))
	}
	process, err := startWatcher(u.stateDir, u.executable, lock, read)
	if err != nil {
		_ = write.Close()
		return nil, errors.Join(err, clearTrial(u.stateDir))
	}
	exited := make(chan struct{})
	go func() {
		_, _ = process.Wait()
		close(exited)
	}()
	if err := waitForWatcher(ctx, u.stateDir, exited); err != nil {
		_ = write.Close()
		return nil, err
	}
	fixtureWatchPoint(u.stateDir, "armed")
	return write, nil
}

func waitForWatcher(ctx context.Context, state string, exited <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		r, err := readTrial(state)
		if err != nil {
			return err
		}
		if r.Phase == armed && r.WatcherPID != 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("Mesh update watcher did not acknowledge: %w", ctx.Err())
		case <-exited:
			return errors.New("Mesh update watcher exited before acknowledging")
		case <-ticker.C:
		}
	}
}

func clearStage(names ...string) error {
	for _, name := range names {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("clear Mesh update staging: %w", err)
		}
	}
	return nil
}

func (u *Updater) stage(ctx context.Context, url, path string, asset Asset, mode os.FileMode) error {
	response, err := u.get(ctx, url)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.ContentLength != -1 && response.ContentLength != asset.Size {
		return errors.New("Mesh update download size differs from signed manifest")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600) //nolint:gosec // the caller chooses the private staging path beside its managed executable
	if err != nil {
		return fmt.Errorf("open Mesh update staging: %w", err)
	}
	writeErr := writeCandidate(f, response.Body, asset, mode)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return fmt.Errorf("stage Mesh executable: %w", err)
	}
	return nil
}

func writeCandidate(f *os.File, source io.Reader, asset Asset, mode os.FileMode) error {
	if err := checkAssetBytes(f, source, asset); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("mark verified Mesh binary executable: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync verified Mesh binary: %w", err)
	}
	return nil
}

func checkAssetBytes(destination io.Writer, source io.Reader, asset Asset) error {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(source, asset.Size+1))
	if err != nil {
		return fmt.Errorf("write Mesh update: %w", err)
	}
	if size != asset.Size || hex.EncodeToString(hash.Sum(nil)) != asset.SHA256 {
		return errors.New("Mesh update executable differs from signed manifest")
	}
	return nil
}

type probeOutput struct{ buffer bytes.Buffer }

func (p *probeOutput) Write(data []byte) (int, error) {
	if len(data) > probeMaxSize-p.buffer.Len() {
		return 0, errors.New("Mesh version probe output exceeded its limit")
	}
	n, err := p.buffer.Write(data)
	if err != nil {
		return n, fmt.Errorf("capture Mesh version: %w", err)
	}
	return n, nil
}

func probeCandidate(ctx context.Context, tag, path string, asset Asset) (release.Build, error) {
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version", "--json") //nolint:gosec // path contains the verified signed executable
	cmd.WaitDelay = time.Second
	var output probeOutput
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		return release.Build{}, fmt.Errorf("probe verified Mesh version: %w", err)
	}
	var build release.Build
	if err := json.Unmarshal(output.buffer.Bytes(), &build); err != nil {
		return release.Build{}, fmt.Errorf("decode verified Mesh version: %w", err)
	}
	if build.Version != tag || build.Platform != asset.Platform || build.Digest != asset.SHA256 || build.Modified {
		return release.Build{}, errors.New("verified Mesh binary reported a different release identity")
	}
	return build, nil
}

func syncParent(executable string) error {
	dir, err := os.Open(filepath.Dir(executable))
	if err != nil {
		return fmt.Errorf("open Mesh executable directory: %w", err)
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("sync Mesh executable directory: %w", err)
	}
	return nil
}
