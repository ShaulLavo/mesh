package wake

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// store makes contents the drop-in at path. There is no moment without a
// drop-in: Mesh's is the only record of the cards it reaches, so it has to be
// there still when anything fails. ready is asked right before the change, after
// the bytes are on the disk, which can take seconds.
func store(path, contents string, ready func() error) error {
	current, err := os.ReadFile(path) //nolint:gosec // Mesh's own name in systemd's directory
	if err == nil && string(current) == contents {
		return ready()
	}
	written, err := writeBeside(path, contents)
	if err != nil {
		return err
	}
	err = ready()
	if err == nil {
		err = move(written, path, unix.RENAME_NOREPLACE)
	}
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return errors.Join(err, os.Remove(written))
	}
	if err := move(written, path, unix.RENAME_EXCHANGE); err != nil {
		return errors.Join(err, os.Remove(written))
	}
	// The bytes are compared after the exchange, so a file that someone saved a
	// moment ago is seen and goes back.
	if isMesh(written) {
		return discard(written, path)
	}
	if err := move(written, path, unix.RENAME_EXCHANGE); err != nil {
		return fmt.Errorf("the former %s is now %s: %w", path, written, err)
	}
	return errors.Join(changedMeanwhile(path), discard(written, path))
}

// remove deletes the drop-in at path if it is Mesh's.
func remove(path string) error {
	aside := filepath.Join(filepath.Dir(path), ".mesh-wake-"+rand.Text())
	err := move(path, aside, unix.RENAME_NOREPLACE)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if isMesh(aside) {
		return discard(aside, path)
	}
	if err := move(aside, path, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("the former %s is now %s: %w", path, aside, err)
	}
	return changedMeanwhile(path)
}

// discard deletes what came from path, unless it was saved there by someone
// else. systemd doesn't read it either way, because of its name.
func discard(aside, path string) error {
	if !isMesh(aside) {
		return fmt.Errorf("the former %s is now %s", path, aside)
	}
	if err := os.Remove(aside); err != nil {
		return fmt.Errorf("delete the former %s: %w", path, err)
	}
	return nil
}

func changedMeanwhile(path string) error {
	return fmt.Errorf("%s was changed while Mesh was working, so Mesh left it as it is. Run the command again", path)
}

// writeText is a variable so tests can fill the disk.
var writeText = (*os.File).WriteString

// writeBeside writes a complete file next to path and returns where.
func writeBeside(path, contents string) (string, error) {
	dir := filepath.Dir(path)
	// 0755 root:root is what systemd's own tools create here, and the files
	// have to be readable for udev.
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: standard permissions for /etc/systemd/network
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	file, err := os.CreateTemp(dir, ".mesh-wake-*")
	if err != nil {
		return "", fmt.Errorf("create %s: %w", path, err)
	}
	_, err = writeText(file, contents)
	if err = errors.Join(err, file.Chmod(0o644), file.Sync(), file.Close()); err != nil {
		return "", fmt.Errorf("write %s: %w", path, errors.Join(err, os.Remove(file.Name())))
	}
	return file.Name(), nil
}

// move never replaces what is at to: flags decide whether it fails then or
// makes the two change places.
func move(from, to string, flags uint) error {
	if err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, flags); err != nil {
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
	return err == nil && (string(contents) == wakeOnContents || string(contents) == wakeOffContents)
}
