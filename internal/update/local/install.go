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

func (u *Updater) install(ctx context.Context, tag, url string, asset Asset) error {
	current, err := os.Lstat(u.executable)
	if err != nil {
		return fmt.Errorf("inspect managed Mesh binary: %w", err)
	}
	if !current.Mode().IsRegular() {
		return errors.New("Mesh updater requires a regular managed executable")
	}
	stage := u.executable + ".update-candidate"
	previous := u.executable + ".update-previous"
	if err := clearStage(stage, previous); err != nil {
		return err
	}
	defer func() { _ = clearStage(stage, previous) }()
	if err := u.stage(ctx, url+asset.Filename, stage, asset, current.Mode().Perm()); err != nil {
		return err
	}
	if err := probeCandidate(ctx, tag, stage, asset); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cancel Mesh update: %w", err)
	}
	if err := os.Link(u.executable, previous); err != nil {
		return fmt.Errorf("preserve previous Mesh executable: %w", err)
	}
	if err := os.Rename(previous, u.executable+".previous"); err != nil {
		return fmt.Errorf("publish previous Mesh executable: %w", err)
	}
	if err := syncParent(u.executable); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cancel Mesh update before activation: %w", err)
	}
	if err := os.Rename(stage, u.executable); err != nil {
		return fmt.Errorf("activate verified Mesh executable: %w", err)
	}
	return nil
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

func probeCandidate(ctx context.Context, tag, path string, asset Asset) error {
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version", "--json") //nolint:gosec // path contains the verified signed executable
	cmd.WaitDelay = time.Second
	var output probeOutput
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("probe verified Mesh version: %w", err)
	}
	var build release.Build
	if err := json.Unmarshal(output.buffer.Bytes(), &build); err != nil {
		return fmt.Errorf("decode verified Mesh version: %w", err)
	}
	if build.Version != tag || build.Platform != asset.Platform || build.Digest != asset.SHA256 || build.Modified {
		return errors.New("verified Mesh binary reported a different release identity")
	}
	return nil
}

func (u *Updater) syncReplacement() (bool, error) {
	if err := syncParent(u.executable); err != nil {
		return false, err
	}
	u.waitingForSync = false
	u.restartReady = true
	return true, nil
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
