// Package foldertest compares folders in tests.
package foldertest

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Snapshot describes everything in a folder: paths, permissions, modification
// times and the contents of files.
func Snapshot(t *testing.T, root string) string {
	t.Helper()
	var snapshot strings.Builder
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		var content []byte
		if info.Mode().IsRegular() {
			content, err = os.ReadFile(path) //nolint:gosec // the test names its own folder
			if err != nil {
				return fmt.Errorf("read %s: %w", path, err)
			}
		}
		fmt.Fprintf(&snapshot, "%s %s %s %q\n", path, info.Mode(), info.ModTime().UTC(), content) //nolint:errcheck // a strings.Builder never fails
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.String()
}
