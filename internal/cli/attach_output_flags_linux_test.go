//go:build linux

package cli

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// The peer writes less than the pipe holds, so a pipe that was not full takes
// all of it without blocking and proves nothing. The pipe keeps the capacity it
// was given: Linux refuses to enlarge one, and makes new ones smaller, while the
// user's other programs hold many.
func TestAttachConcurrentWriterStartsWithAFullPipe(t *testing.T) {
	var capacity int
	filled := exerciseConcurrentPipeWriter(t, func(output *os.File) int {
		var err error
		capacity, err = unix.FcntlInt(output.Fd(), unix.F_GETPIPE_SZ, 0)
		if err != nil {
			t.Fatal(err)
		}
		return capacity / 2
	})
	if filled != int64(capacity) {
		t.Errorf("the pipe held %d bytes before the peer wrote, want its whole capacity of %d", filled, capacity)
	}
}
