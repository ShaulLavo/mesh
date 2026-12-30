package wake

import "testing"

// WriteLinkFile lets a test in wake_test call it. That package can use the
// command line, which imports this one.
var WriteLinkFile = writeLinkFile

// UseLinkDir moves the network files to dir and returns the path of Mesh's.
func UseLinkDir(t *testing.T, dir string) string {
	t.Helper()
	before := linkDir
	linkDir = dir
	t.Cleanup(func() { linkDir = before })
	return linkFilePath()
}
