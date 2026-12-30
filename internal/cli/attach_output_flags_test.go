//go:build !windows

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/testenv"
)

func TestAttachNeverMakesSharedOutputNonblocking(t *testing.T) {
	for _, cancelAttachment := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelAttachment), func(t *testing.T) {
			input, err := os.CreateTemp(t.TempDir(), "input")
			if err != nil {
				t.Fatal(err)
			}
			reader, output, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = input.Close(); _ = reader.Close(); _ = output.Close() })
			// Model an inherited, blocking stdout, not os.Pipe's pollable file.
			_ = output.Fd()
			assertOutputBlocking(t, output, "before attachment")
			conn := &flagCheckConn{outputCancelConn: &outputCancelConn{
				frames: make(chan protocol.Frame, 2), closed: make(chan struct{}),
			}, ready: make(chan struct{})}
			conn.frames <- mustCommandControlFrame(protocol.Control{Type: protocol.TypeAttached, SessionID: "7K3D"})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := Attach(ctx, AttachOptions{SessionID: "7K3D", Conn: conn, In: input, Out: output})
				done <- err
			}()
			select {
			case <-conn.ready:
			case <-time.After(testenv.HangTimeout):
				t.Fatal("attachment did not acknowledge")
			}
			assertOutputBlocking(t, output, "during attachment")
			if cancelAttachment {
				cancel()
			} else {
				conn.frames <- mustCommandControlFrame(protocol.Control{Type: protocol.TypeExit, SessionID: "7K3D"})
			}
			select {
			case err := <-done:
				if cancelAttachment && !errors.Is(err, context.Canceled) {
					t.Errorf("cancelled attachment = %v", err)
				}
				if !cancelAttachment && err != nil {
					t.Errorf("completed attachment = %v", err)
				}
			case <-time.After(testenv.HangTimeout):
				t.Fatal("attachment did not return")
			}
			assertOutputBlocking(t, output, "after attachment")
		})
	}
}

func TestAttachDoesNotMakeConcurrentPipeWriterFailWithEAGAIN(t *testing.T) {
	exerciseConcurrentPipeWriter(t, func(*os.File) int { return 64 << 10 })
}

// exerciseConcurrentPipeWriter fills a pipe, then has a peer write to it while an
// attachment owns it. peerSize picks how much for that pipe. It returns how much
// the pipe held before the peer wrote.
func exerciseConcurrentPipeWriter(t *testing.T, peerSize func(*os.File) int) int64 {
	t.Helper()
	input, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	reader, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close(); _ = reader.Close(); _ = output.Close() })
	fd, err := unix.Dup(int(output.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	peer := os.NewFile(uintptr(fd), "concurrent-output")
	t.Cleanup(func() { _ = peer.Close() })
	peerBytes := peerSize(output)
	filled := prefillConcurrentPipe(t, fd)
	assertOutputBlocking(t, output, "after prefill, before attachment")
	conn := &flagCheckConn{outputCancelConn: &outputCancelConn{frames: make(chan protocol.Frame, 2), closed: make(chan struct{})}, ready: make(chan struct{})}
	conn.frames <- mustCommandControlFrame(protocol.Control{Type: protocol.TypeAttached, SessionID: "7K3D"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Attach(ctx, AttachOptions{SessionID: "7K3D", Conn: conn, In: input, Out: output})
		done <- err
	}()
	select {
	case <-conn.ready:
	case <-time.After(testenv.HangTimeout):
		t.Fatal("attachment did not acknowledge")
	}
	assertOutputBlocking(t, output, "during concurrent attachment")
	payload := bytes.Repeat([]byte("p"), 512)
	started := make(chan struct{})
	written := make(chan error, 1)
	go func() {
		close(started)
		assertOutputBlocking(t, output, "at the peer's write attempt")
		for range peerBytes / len(payload) {
			n, err := unix.Write(fd, payload)
			if err != nil {
				written <- err
				return
			}
			if n != len(payload) {
				written <- io.ErrShortWrite
				return
			}
		}
		written <- nil
	}()
	<-started
	drained := make(chan int64, 1)
	go func() { n, _ := io.Copy(io.Discard, reader); drained <- n }()
	if err := <-written; err != nil {
		t.Errorf("concurrent writer failed during attachment: %v", err)
	}
	assertOutputBlocking(t, output, "after concurrent writes")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled pipe attachment = %v", err)
		}
	case <-time.After(testenv.HangTimeout):
		_ = reader.Close()
		<-done
		t.Error("cancelled attachment did not return")
	}
	_ = peer.Close()
	_ = output.Close()
	n := <-drained
	if want := filled + int64(peerBytes); n != want {
		t.Errorf("concurrent output drained %d bytes, want %d", n, want)
	}
	return filled
}

func prefillConcurrentPipe(t *testing.T, fd int) int64 {
	t.Helper()
	probe, err := unix.Dup(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(probe) }()
	flags, err := unix.FcntlInt(uintptr(probe), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.FcntlInt(uintptr(probe), unix.F_SETFL, flags|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	// This is an owned fixture pipe, before attachment or any peer writer.
	// A dup shares flags, so restore them before returning, not at test cleanup.
	defer func() {
		if _, err := unix.FcntlInt(uintptr(probe), unix.F_SETFL, flags); err != nil {
			t.Fatalf("restore prefill flags: %v", err)
		}
	}()
	payload := bytes.Repeat([]byte("f"), 512)
	var filled int64
	for {
		n, err := unix.Write(probe, payload)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			if filled == 0 {
				t.Fatal("pipe reported exhaustion without any prefill")
			}
			return filled
		}
		if err != nil {
			t.Fatal(err)
		}
		if n != len(payload) {
			t.Fatalf("prefill wrote %d bytes, want %d", n, len(payload))
		}
		filled += int64(n)
	}
}

func assertOutputBlocking(t *testing.T, output *os.File, stage string) {
	t.Helper()
	raw, err := output.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var flags int
	var queryErr error
	if err := raw.Control(func(fd uintptr) { flags, queryErr = unix.FcntlInt(fd, unix.F_GETFL, 0) }); err != nil {
		t.Fatal(err)
	}
	if queryErr != nil {
		t.Fatal(queryErr)
	}
	if flags&unix.O_NONBLOCK != 0 {
		t.Errorf("original stdout has O_NONBLOCK %s", stage)
	}
}

type flagCheckConn struct {
	*outputCancelConn
	ready     chan struct{}
	ack       bool
	onceReady sync.Once
}

func (c *flagCheckConn) ReadFrame() (protocol.Frame, error) {
	if c.ack {
		c.onceReady.Do(func() { close(c.ready) })
	}
	frame, err := c.outputCancelConn.ReadFrame()
	if err == nil && frame.Kind == protocol.KindControl {
		control, _ := protocol.DecodeControl(frame.Payload)
		if control.Type == protocol.TypeAttached {
			c.ack = true
		}
	}
	return frame, err
}
