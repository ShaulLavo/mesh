package updatebootstrap

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The paired-read instrument must show a slow first read for a file whose
// bytes were written past the cache. This control is reported and does not
// stop the capture: the paired reads are context for the digest stage only.
func diagControlCache(t *testing.T) {
	dir, err := os.MkdirTemp("", "dg")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "uncached")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	_, flagErr := unix.FcntlInt(file.Fd(), unix.F_NOCACHE, 1)
	block := make([]byte, 1<<20)
	for i := range block {
		block[i] = byte(i * 31)
	}
	for range 96 {
		if _, err := file.Write(block); err != nil {
			t.Fatal(err)
		}
	}
	syncErr := file.Sync()
	_ = file.Close()
	buffer := make([]byte, 1<<20)
	first, size := diagReadOnce(path, buffer)
	repeat, _ := diagReadOnce(path, buffer)
	detected := first > 2*repeat && first > 10*time.Millisecond
	t.Logf("DIAG CONTROL uncached-96MiB first=%sms repeat=%sms bytes=%d detected=%v nocacheErr=%v syncErr=%v",
		diagMillis(first), diagMillis(repeat), size, detected, flagErr, syncErr)
}
