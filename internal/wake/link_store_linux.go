package wake

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
)

// store makes contents the drop-in at path, or removes it when contents is
// empty. It never replaces a file and deletes only Mesh's own. udev is told
// every time, because an earlier run may have failed there.
func (l *linkFiles) store(ctx context.Context, path, contents string) error {
	current, err := os.ReadFile(path) //nolint:gosec // Mesh's own name in systemd's directory
	if errors.Is(err, os.ErrNotExist) && contents == "" {
		return nil
	}
	if err == nil && string(current) == contents {
		return l.reload(ctx)
	}
	aside, err := takeAside(path)
	if err != nil {
		return err
	}
	if contents != "" {
		err = createDropIn(path, contents)
	}
	if err == nil {
		err = l.reload(ctx)
	}
	// A removal that failed is undone, so that the next run finds it to do.
	switch {
	case aside == "":
		return err
	case err != nil && contents == "":
		return errors.Join(err, putBack(aside, path))
	}
	return errors.Join(err, os.Remove(aside))
}

// takeAside moves Mesh's drop-in away and returns its new path, or nothing when
// there is none. The bytes are compared after the move, so a file that someone
// saved a moment ago is seen and goes back.
func takeAside(path string) (string, error) {
	aside := filepath.Join(filepath.Dir(path), ".mesh-wake-"+rand.Text())
	err := moveTo(path, aside)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if isMesh(aside) {
		return aside, nil
	}
	if err := putBack(aside, path); err != nil {
		return "", err
	}
	return "", changedMeanwhile(path)
}

func changedMeanwhile(path string) error {
	return fmt.Errorf("%s was changed while Mesh was working, so Mesh left it as it is. Run the command again", path)
}

func putBack(aside, path string) error {
	if err := moveTo(aside, path); err != nil {
		return fmt.Errorf("the former %s is now %s: %w", path, aside, err)
	}
	return nil
}

// createDropIn writes a complete file or none.
func createDropIn(path, contents string) error {
	dir := filepath.Dir(path)
	// 0755 root:root is what systemd's own tools create here, and the files
	// have to be readable for udev.
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: standard permissions for /etc/systemd/network
		return fmt.Errorf("create %s: %w", dir, err)
	}
	file, err := os.CreateTemp(dir, ".mesh-wake-*")
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.WriteString(contents)
	if err = errors.Join(err, file.Chmod(0o644), file.Sync(), file.Close()); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	err = moveTo(file.Name(), path)
	if errors.Is(err, os.ErrExist) {
		return changedMeanwhile(path)
	}
	return err
}

// moveTo fails when there is something at to already.
func moveTo(from, to string) error {
	if err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("move %s to %s: %w", from, to, err)
	}
	return nil
}

// isMesh is true only for a regular file with exactly what Mesh writes.
func isMesh(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	contents, err := os.ReadFile(path) //nolint:gosec // Mesh's own name in systemd's directory
	known := append([]string{wakeOnContents, wakeOffContents}, earlierContents...)
	return err == nil && slices.Contains(known, string(contents))
}
