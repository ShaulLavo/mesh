package oneshot

import (
	"bytes"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestObserveCanStopOnEitherStreamBeyondCapture(t *testing.T) {
	for _, name := range []string{"stdout", "stderr"} {
		t.Run(name, func(t *testing.T) {
			testObservedStop(t, name)
		})
	}
}

func testObservedStop(t *testing.T, streamName string) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "member")
	outputFD := "1"
	if streamName == "stderr" {
		outputFD = "2"
	}
	spec := shellSpec(t, `sleep 30 >/dev/null 2>&1 & echo "$!" > "$1"; printf 'prefix!' >&`+outputFD+`; exec sleep 30`, 3, hangCap)
	spec.Args = append(spec.Args, "guard-fixture", pidFile)
	spec.Observe = func(stream string, chunk []byte) bool {
		return stream == streamName && bytes.IndexByte(chunk, '!') >= 0
	}
	result := runToEnd(t, spec)
	if result.TimedOut || signalOf(t, result) != syscall.SIGKILL {
		t.Fatal("observed marker did not stop the command")
	}
	stream := result.Stdout
	if streamName == "stderr" {
		stream = result.Stderr
	}
	if string(stream.Bytes) != "pre" || !stream.Truncated {
		t.Fatalf("test did not observe bytes beyond capture: %+v", stream)
	}
	assertGone(t, readPID(t, pidFile))
}

func TestStopNowUsesTheGroupOwner(t *testing.T) {
	spec := shellSpec(t, "exec sleep 30", 1024, hangCap)
	before := time.Now()
	run, err := Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { run.StopNow(); waitRun(t, run) })
	after := time.Now()
	if started := run.StartedAt(); started.Before(before) || started.After(after) {
		t.Fatal("launch timestamp was not sampled inside Start")
	}
	if run.PID() <= 0 {
		t.Fatal("group leader PID was not published")
	}
	run.StopNow()
	run.StopNow()
	result := waitRun(t, run)
	if result.TimedOut || signalOf(t, result) != syscall.SIGKILL {
		t.Fatal("out-of-band stop did not kill the group")
	}
}

func TestObservedDrainKeepsUnreadBytesAfterIdleCutoff(t *testing.T) {
	stream := &stream{observe: func([]byte) {}, done: make(chan struct{})}
	old := monotonic() - int64(drainSilence+time.Second)
	stream.lastRead.Store(old)
	hard, stop := make(chan struct{}), make(chan struct{})
	defer close(stop)
	exited := make(chan bool, 1)
	go func() { exited <- stream.awaitQuiet(hard, stop, old) }()
	// Model a reader that finishes its buffered work after the ordinary
	// silence cutoff. No duration is asserted for guarded execution itself.
	select {
	case result := <-exited:
		t.Fatalf("idle cutoff finished an observed stream: ended=%v", result)
	case <-time.After(25 * time.Millisecond):
	}
	close(stream.done)
	select {
	case result := <-exited:
		if !result {
			t.Fatal("observed stream did not drain to EOF")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("observed drain did not finish")
	}
}
