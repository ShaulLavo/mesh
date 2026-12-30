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

// Snapshot describes everything in a folder: paths, permissions, sizes, times
// and the contents of files. The access times are left out.
func Snapshot(t *testing.T, root string) string {
	t.Helper()
	var snapshot strings.Builder
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var content []byte
		if info.Mode().IsRegular() {
			content, err = os.ReadFile(path) //nolint:gosec // the test names its own folder
			if err != nil {
				return err
			}
		}
		_, err = fmt.Fprintf(&snapshot, "%s %s %s %q\n", path, info.Mode(), info.ModTime().UTC(), content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.String()
}
