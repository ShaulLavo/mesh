//go:build linux

package cli

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// The peer writes half of what the pipe holds, so a pipe that was not full takes
// all of it without blocking and proves nothing.
func TestAttachConcurrentWriterStartsWithAFullPipe(t *testing.T) {
	var capacity int
	filled := exerciseConcurrentPipeWriter(t, func(output *os.File) int {
		capacity = enlargedPipe(t, output)
		return capacity / 2
	})
	if filled != int64(capacity) {
		t.Errorf("the pipe held %d bytes before the peer wrote, want its whole capacity of %d", filled, capacity)
	}
}

// enlargedPipe asks for a 128 KiB pipe and returns the capacity the pipe has.
// Linux refuses with EPERM while the user's other programs hold many pipes. The
// pipe then keeps the capacity it was made with.
func enlargedPipe(t *testing.T, output *os.File) int {
	t.Helper()
	_, err := unix.FcntlInt(output.Fd(), unix.F_SETPIPE_SZ, 128<<10)
	if err != nil && !errors.Is(err, unix.EPERM) {
		t.Fatal(err)
	}
	capacity, err := unix.FcntlInt(output.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		t.Fatal(err)
	}
	return capacity
}
