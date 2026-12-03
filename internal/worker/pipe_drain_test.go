package worker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/session/execution"
)

// hangCap only catches a stuck test; no assertion depends on it elapsing.
const hangCap = 30 * time.Second

// pipeDrainStream is one pipe reader feeding a real capture, with the pipe's
// write end standing in for the leader and its descendants.
type pipeDrainStream struct {
	reader *pipeReader
	writes *os.File
}

type pipeDrainFixture struct {
	root    string
	binding execution.Binding
	streams []*pipeDrainStream
	stop    context.CancelFunc
	running sync.WaitGroup
}

// spawn runs fn on a goroutine the fixture waits for before the test's
// temporary directory is removed.
func (f *pipeDrainFixture) spawn(fn func()) { f.running.Go(fn) }

// release stops everything the fixture started and waits for it, so nothing is
// still writing into the temporary directory when it is removed. Capture
// finishes after abort because its write loop exits on the abort and Finish
// waits for that exit.
func (f *pipeDrainFixture) release() {
	f.stop()
	for _, s := range f.streams {
		_ = s.reader.file.Close()
		_ = s.writes.Close()
		s.reader.capture.Abort()
	}
	f.running.Wait()
	for _, s := range f.streams {
		_, _ = s.reader.capture.Finish(context.Background(), "interrupted")
	}
}

func newPipeDrainFixture(t *testing.T, names ...string) *pipeDrainFixture {
	t.Helper()
	root := t.TempDir()
	ref, err := session.NewReservation("7ABC", "boot", session.PipeExecution)
	if err != nil {
		t.Fatal(err)
	}
	binding := execution.NewBinding(execution.Key{Host: "host", Class: "local-account", Principal: "account", Opaque: "pipe-drain"},
		execution.Intent{Kind: execution.KindPipe, Stdin: execution.StdinClosed}, ref, nil)
	ctx, stop := context.WithCancel(t.Context())
	f := &pipeDrainFixture{root: root, binding: binding, stop: stop}
	// Registered before any stream opens and after the temporary directory, so a
	// failed setup still releases what opened, ahead of the directory's removal.
	t.Cleanup(f.release)
	for _, name := range names {
		s := f.addStream(t, name)
		f.spawn(func() { s.reader.read(ctx) })
	}
	return f
}

// addStream opens one pipe and capture. A stream joins f.streams only once
// complete, so a failure here closes what it had opened.
func (f *pipeDrainFixture) addStream(t *testing.T, name string) *pipeDrainStream {
	t.Helper()
	reads, writes, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	capture, err := execution.OpenCapture(f.root, f.binding, name)
	if err != nil {
		_ = reads.Close()
		_ = writes.Close()
		t.Fatal(err)
	}
	s := &pipeDrainStream{writes: writes, reader: &pipeReader{file: reads, capture: capture, done: make(chan string, 1)}}
	f.streams = append(f.streams, s)
	return s
}

func (f *pipeDrainFixture) readers() []*pipeReader {
	readers := make([]*pipeReader, len(f.streams))
	for i, s := range f.streams {
		readers[i] = s.reader
	}
	return readers
}

func (f *pipeDrainFixture) drain(limits pipeDrainLimits) []string {
	return drainPipe(f.readers(), f.stop, limits)
}

// stallStream holds the stream's capture lock so its commits cannot finish.
func (f *pipeDrainFixture) stallStream(t *testing.T, stream string) *execution.Fence {
	t.Helper()
	files, err := execution.OpenFiles(f.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	name := filepath.Join("execution", "attempts", f.binding.Reservation.Instance, stream, "stream.lock")
	stall, err := files.LockExisting(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return stall
}

// A loaded disk makes the capture slower than the child, so the leader can exit
// while the reader still holds bytes the leader wrote. Those bytes belong in the
// result while the capture is making progress.
func TestPipeDrainKeepsOutputTheLeaderWroteWhileTheCaptureCatchesUp(t *testing.T) {
	f := newPipeDrainFixture(t, execution.StreamStdout)
	stall := f.stallStream(t, execution.StreamStdout)
	payload := bytes.Repeat([]byte("x"), 4<<20)
	f.spawn(func() {
		_, _ = f.streams[0].writes.Write(payload)
		_ = f.streams[0].writes.Close()
	})
	silence := 50 * time.Millisecond
	// The stall outlasts the silence window many times over, but stays inside
	// the capture's own lock wait so the commit succeeds once it ends.
	time.AfterFunc(8*silence, func() { _ = stall.Close() })
	reasons := f.drain(pipeDrainLimits{silence: silence, total: time.Minute})
	if reasons[0] != "eof" {
		t.Fatalf("drain reason = %q, want eof", reasons[0])
	}
	summary, err := f.streams[0].reader.capture.Finish(t.Context(), reasons[0])
	if err != nil {
		t.Fatal(err)
	}
	if !summary.EOF || summary.Loss != "" || summary.ObservedEnd != strconv.Itoa(len(payload)) {
		t.Fatalf("capture summary = %+v, want eof with %d bytes and no loss", summary, len(payload))
	}
}

// The leader can exit with its last output still in the pipe and the reader
// blocked on a slow capture. The drain bound covers what descendants add
// afterwards, so it must not cut off the output the leader left.
func TestPipeDrainBoundKeepsOutputTheLeaderLeftInThePipe(t *testing.T) {
	f := newPipeDrainFixture(t, execution.StreamStdout)
	stall := f.stallStream(t, execution.StreamStdout)
	t.Cleanup(func() { _ = stall.Close() })
	// Fill the capture queue, the reader's hand and the pipe, as a leader that
	// wrote everything it could before exiting.
	writes := f.streams[0].writes
	if err := writes.SetWriteDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	written, err := writes.Write(bytes.Repeat([]byte("x"), 4<<20))
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("filling write = %d bytes, %v; want it to stop at a full pipe", written, err)
	}
	if err := writes.Close(); err != nil {
		t.Fatal(err)
	}
	total := 50 * time.Millisecond
	time.AfterFunc(8*total, func() { _ = stall.Close() })
	reasons := f.drain(pipeDrainLimits{silence: time.Minute, total: total, owed: hangCap})
	if reasons[0] != "eof" {
		t.Fatalf("drain reason = %q, want eof", reasons[0])
	}
	summary, err := f.streams[0].reader.capture.Finish(t.Context(), reasons[0])
	if err != nil {
		t.Fatal(err)
	}
	if !summary.EOF || summary.ObservedEnd != strconv.Itoa(written) {
		t.Fatalf("capture summary = %+v, want eof with all %d bytes the leader wrote", summary, written)
	}
}

// A reader still counts as waiting for a moment after its read returns. A
// silence check in that moment must not close a pipe that holds more of the
// leader's output.
func TestPipeDrainSilenceKeepsOutputQueuedBehindAReturnedRead(t *testing.T) {
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	held := t.Context()
	afterPipeRead = func() {
		once.Do(func() {
			close(paused)
			// The test's end also releases the reader, so a failed check
			// cannot leave cleanup waiting on it.
			select {
			case <-resume:
			case <-held.Done():
			}
		})
	}
	t.Cleanup(func() { afterPipeRead = func() {} })
	f := newPipeDrainFixture(t, execution.StreamStdout)
	writes := f.streams[0].writes
	if _, err := writes.Write([]byte("first:")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-paused:
	case <-time.After(hangCap):
		t.Fatal("reader never read")
	}
	if _, err := writes.Write([]byte("leader tail")); err != nil {
		t.Fatal(err)
	}
	if err := writes.Close(); err != nil {
		t.Fatal(err)
	}
	silence := 50 * time.Millisecond
	time.AfterFunc(6*silence, func() { close(resume) })
	reasons := f.drain(pipeDrainLimits{silence: silence, total: time.Minute, owed: hangCap})
	if reasons[0] != "eof" {
		t.Fatalf("drain reason = %q, want eof", reasons[0])
	}
	summary, err := f.streams[0].reader.capture.Finish(t.Context(), reasons[0])
	if err != nil {
		t.Fatal(err)
	}
	if !summary.EOF || summary.ObservedEnd != strconv.Itoa(len("first:leader tail")) {
		t.Fatalf("capture summary = %+v, want eof with all %d bytes", summary, len("first:leader tail"))
	}
}

// A reader can pause right after taking the leader's last bytes, with every
// writer already closed. The pipe is then empty but at EOF, and neither the
// silence check nor the drain bound may cut the reader off before it sees EOF.
func TestPipeDrainLetsAPausedReaderSeeEOF(t *testing.T) {
	limits := map[string]pipeDrainLimits{
		"silence": {silence: 50 * time.Millisecond, total: time.Minute, owed: hangCap},
		"bound":   {silence: time.Minute, total: 50 * time.Millisecond, owed: hangCap},
	}
	for name, limit := range limits {
		t.Run(name, func(t *testing.T) { checkPausedReaderSeesEOF(t, limit) })
	}
}

func checkPausedReaderSeesEOF(t *testing.T, limits pipeDrainLimits) {
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	held := t.Context()
	afterPipeRead = func() {
		once.Do(func() {
			close(paused)
			select {
			case <-resume:
			case <-held.Done():
			}
		})
	}
	t.Cleanup(func() { afterPipeRead = func() {} })
	f := newPipeDrainFixture(t, execution.StreamStdout)
	writes := f.streams[0].writes
	if _, err := writes.Write([]byte("last bytes")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-paused:
	case <-time.After(hangCap):
		t.Fatal("reader never read")
	}
	if err := writes.Close(); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() { close(resume) })
	if reasons := f.drain(limits); reasons[0] != "eof" {
		t.Fatalf("drain reason = %q, want eof", reasons[0])
	}
}

// A capture that stays blocked past the drain bound loses the bytes the reader
// holds, and the final flush reports that instead of claiming a result.
func TestPipeDrainReportsNotRecordedWhileTheCaptureStaysBlocked(t *testing.T) {
	f := newPipeDrainFixture(t, execution.StreamStdout)
	// The handle must stay referenced: a collected Fence closes its file, which
	// releases the lock and lets the commit through.
	stall := f.stallStream(t, execution.StreamStdout)
	t.Cleanup(func() { _ = stall.Close() })
	runtime.GC() // a lost reference would release the lock here, on every platform
	f.spawn(func() { _, _ = f.streams[0].writes.Write(bytes.Repeat([]byte("x"), 4<<20)) })
	reasons := f.drain(pipeDrainLimits{silence: time.Minute, total: 200 * time.Millisecond, owed: 200 * time.Millisecond})
	if reasons[0] != pipeDrainCutoff {
		t.Fatalf("drain reason = %q, want %q", reasons[0], pipeDrainCutoff)
	}
	result := execution.Result{Capture: captureComplete}
	finishPipeCapture(f.readers(), reasons, &result, 200*time.Millisecond)
	if result.Capture != execution.CaptureNotRecorded || len(result.Streams) != 0 {
		t.Fatalf("result = capture %q with %d streams, want %q with none", result.Capture, len(result.Streams), execution.CaptureNotRecorded)
	}
}

func TestPipeDrainCutsOffADescendantThatStaysSilent(t *testing.T) {
	f := newPipeDrainFixture(t, execution.StreamStdout)
	if _, err := f.streams[0].writes.Write([]byte("leader")); err != nil {
		t.Fatal(err)
	}
	// The write end stays open, as a descendant holding the descriptor would.
	if reasons := f.drain(pipeDrainLimits{silence: 50 * time.Millisecond, total: time.Minute}); reasons[0] != pipeDrainCutoff {
		t.Fatalf("drain reason = %q, want %q", reasons[0], pipeDrainCutoff)
	}
}

func TestPipeDrainCutsOffADescendantThatKeepsWriting(t *testing.T) {
	f := newPipeDrainFixture(t, execution.StreamStdout)
	f.spawn(func() {
		for {
			if _, err := f.streams[0].writes.Write([]byte("x")); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	if reasons := f.drain(pipeDrainLimits{silence: time.Minute, total: 200 * time.Millisecond}); reasons[0] != pipeDrainCutoff {
		t.Fatalf("drain reason = %q, want %q", reasons[0], pipeDrainCutoff)
	}
}

// keepBusy writes a byte every few milliseconds until stop closes or the
// descriptor does, then closes the write end like a finished descendant.
func keepBusy(s *pipeDrainStream, stop <-chan struct{}) {
	defer func() { _ = s.writes.Close() }()
	for writeBusyByte(s, stop) {
	}
}

// writeBusyByte waits a few milliseconds, then writes one byte. It reports
// false once the test asks to stop or the descriptor is closed.
func writeBusyByte(s *pipeDrainStream, stop <-chan struct{}) bool {
	select {
	case <-stop:
		return false
	case <-time.After(5 * time.Millisecond):
	}
	_, err := s.writes.Write([]byte("x"))
	return err == nil
}

// closed reports whether the descriptor has been closed by its cutoff.
func closed(file *os.File) bool {
	_, err := file.Stat()
	return errors.Is(err, os.ErrClosed)
}

func awaitClosed(t *testing.T, file *os.File, what string) {
	t.Helper()
	deadline := time.Now().Add(hangCap)
	for !closed(file) {
		if time.Now().After(deadline) {
			t.Fatalf("%s was not cut off while the other stream stayed busy", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitWriteRefused writes until the pipe's read end is gone.
func awaitWriteRefused(t *testing.T, writes *os.File, what string) {
	t.Helper()
	deadline := time.Now().Add(hangCap)
	for {
		if _, err := writes.Write([]byte("late")); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s reader kept its descriptor open after its cutoff", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Each descriptor has its own silence window, whichever stream is silent and
// whichever the other stream keeps busy.
func TestPipeDrainCutsOffASilentStreamWhileTheOtherStaysBusy(t *testing.T) {
	for _, silent := range []string{execution.StreamStdout, execution.StreamStderr} {
		t.Run(silent+" silent", func(t *testing.T) {
			busy := execution.StreamStderr
			if silent == execution.StreamStderr {
				busy = execution.StreamStdout
			}
			f := newPipeDrainFixture(t, silent, busy)
			quiet, active := f.streams[0], f.streams[1]
			stopWriting := make(chan struct{})
			f.spawn(func() { keepBusy(active, stopWriting) })
			reasons := make(chan []string, 1)
			f.spawn(func() { reasons <- f.drain(pipeDrainLimits{silence: 200 * time.Millisecond, total: time.Minute}) })
			awaitClosed(t, quiet.reader.file, silent)
			// Close marks the file closed at once, but the descriptor itself
			// closes only after the blocked read returns. Once it has, the
			// pipe refuses writes.
			awaitWriteRefused(t, quiet.writes, silent)
			close(stopWriting)
			select {
			case got := <-reasons:
				if got[0] != pipeDrainCutoff {
					t.Fatalf("%s reason = %q, want %q", silent, got[0], pipeDrainCutoff)
				}
			case <-time.After(hangCap):
				t.Fatal("drain did not finish")
			}
		})
	}
}
