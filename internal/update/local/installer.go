package local

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	installscript "github.com/shaul/mesh/scripts/install"
	"golang.org/x/sys/unix"
)

// InstallLocked runs the shell installer it reads from script with the same lock as the updater.
// Keeping the descriptor in the shell keeps it held even if its caller exits.
func InstallLocked(binary, state, expected string, script io.Reader, args []string) error {
	if !filepath.IsAbs(binary) || filepath.Base(binary) != "mesh" || !filepath.IsAbs(state) {
		return errors.New("Mesh installation requires absolute binary and state paths")
	}
	directory := filepath.Dir(binary)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return fmt.Errorf("create Mesh installation directory: %w", err)
	}
	directory, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return fmt.Errorf("resolve Mesh installation directory: %w", err)
	}
	binary = filepath.Join(directory, "mesh")
	lock, err := lockExecutable(binary)
	if err != nil {
		return err
	}
	defer lock.Close() //nolint:errcheck // error path only; exec passes the lock to the installer
	record, err := readTrial(state)
	if err != nil {
		return err
	}
	if record.Phase != "" {
		return errUpdateBusy
	}
	if expected != "" {
		digest, err := fileDigest(binary)
		if err != nil {
			return err
		}
		if digest != expected {
			return errors.New("the Mesh binary changed since the upload was skipped; run mesh add again")
		}
	}
	if _, err := unix.FcntlInt(lock.Fd(), unix.F_SETFD, 0); err != nil {
		return fmt.Errorf("pass the Mesh installation lock: %w", err)
	}
	source, err := io.ReadAll(script)
	if err != nil {
		return fmt.Errorf("read the Mesh installer: %w", err)
	}
	command := installscript.Command(runtime.GOOS, string(source), args...)
	if err := unix.Exec(command[0], command, os.Environ()); err != nil {
		return fmt.Errorf("run the locked Mesh installer: %w", err)
	}
	return nil
}
