package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/muesli/cancelreader"

	"github.com/shaul/mesh/internal/protocol"
)

type attachmentInputRelay struct {
	terminal AttachTerminal
	keys     *attachmentKeys
	session  protocol.SessionID
	send     func(protocol.Frame) error
	done     <-chan struct{}
	detach   func()
	// A reset must also discard bytes already read but not yet sent.
	pipeline  sync.Mutex
	stateMu   sync.Mutex
	resetting chan struct{}

	// scanMu keeps input in order between the reader, which holds the pipeline
	// while it blocks, and the timer that ends the wait for a key sequence.
	scanMu  sync.Mutex
	scanner inputScanner
	waiting *time.Timer
	// The timer detaches while the reader still blocks. What the reader brings
	// after that belongs to nobody.
	detached  bool
	detaching sync.WaitGroup
}

func (r *attachmentInputRelay) reset() error {
	if r.terminal.ResetInput == nil {
		return errors.New("terminal input cannot discard buffered data after reconnect")
	}
	resetDone := make(chan struct{})
	r.stateMu.Lock()
	r.resetting = resetDone
	r.stateMu.Unlock()
	r.terminal.CancelInput()
	r.pipeline.Lock()
	defer r.pipeline.Unlock()
	r.scanMu.Lock()
	r.scanner = inputScanner{}
	r.scanMu.Unlock()
	err := r.terminal.ResetInput()
	r.stateMu.Lock()
	r.resetting = nil
	close(resetDone)
	r.stateMu.Unlock()
	return err
}

func (r *attachmentInputRelay) pendingReset() <-chan struct{} {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.resetting
}

func relayInput(r *attachmentInputRelay) {
	defer r.finish()
	buf := make([]byte, 4096)
	for {
		resetDone, detached, err := r.readAndSend(buf)
		if resetDone != nil {
			<-resetDone
			continue
		}
		if detached {
			r.detach()
			return
		}
		if err != nil {
			return
		}
	}
}

// finish drops a key that still waits and joins a detach the timer began.
func (r *attachmentInputRelay) finish() {
	r.scanMu.Lock()
	r.scanner = inputScanner{}
	r.scanMu.Unlock()
	r.detaching.Wait()
}

func (r *attachmentInputRelay) readAndSend(buf []byte) (<-chan struct{}, bool, error) {
	r.pipeline.Lock()
	defer r.pipeline.Unlock()
	select {
	case <-r.done:
		return nil, false, io.EOF
	default:
	}
	if resetDone := r.pendingReset(); resetDone != nil {
		return resetDone, false, nil
	}
	n, err := r.terminal.Input.Read(buf)
	if resetDone := r.pendingReset(); resetDone != nil {
		return resetDone, false, nil
	}
	return nil, r.forward(buf[:n], err != nil), err
}

// forward sends input to the session and reports whether a detach key ended it.
// The last input has nothing to wait for.
func (r *attachmentInputRelay) forward(input []byte, last bool) bool {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	if r.detached {
		return false
	}
	if r.keys.raw {
		r.sendInput(slices.Clone(input))
		return false
	}
	// A slow send can outlast the wait before the timer runs. What comes now is
	// then a key of its own.
	if r.waitedEnough() {
		if r.scanner.takeKey() {
			return true
		}
		r.sendInput(r.scanner.release())
	}
	payload, detached := r.scanner.scan(r.keys.claimed(), input)
	r.sendInput(payload)
	if detached {
		return true
	}
	if last {
		if r.scanner.takeKey() {
			return true
		}
		r.sendInput(r.scanner.release())
		return false
	}
	if r.scanner.holding() {
		r.startWaiting()
	}
	return false
}

func (r *attachmentInputRelay) waitedEnough() bool {
	return time.Since(r.scanner.heldAt) >= keySequenceWait
}

func (r *attachmentInputRelay) startWaiting() {
	left := time.Until(r.scanner.heldAt.Add(keySequenceWait))
	if r.waiting == nil {
		r.waiting = time.AfterFunc(left, r.endWaiting)
		return
	}
	r.waiting.Reset(left)
}

func (r *attachmentInputRelay) endWaiting() {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	// More input may have arrived first and begun a wait of its own.
	if !r.waitedEnough() || r.pendingReset() != nil {
		return
	}
	if r.scanner.takeKey() {
		r.detached = true
		r.detaching.Go(r.detach)
		return
	}
	r.sendInput(r.scanner.release())
}

func (r *attachmentInputRelay) sendInput(payload []byte) {
	if len(payload) == 0 {
		return
	}
	// Failed writes drop one keystroke batch. Retiring the reader would leave
	// a reconnecting session painting output with no keyboard or detach key.
	_ = r.send(protocol.Frame{Kind: protocol.KindInput, Session: r.session, Payload: payload})
}

type restartableAttachmentInput struct {
	file    *os.File
	mu      sync.Mutex
	current cancelreader.CancelReader
}

func (r *restartableAttachmentInput) Read(buf []byte) (int, error) {
	r.mu.Lock()
	reader := r.current
	r.mu.Unlock()
	if reader == nil {
		return 0, cancelreader.ErrCanceled
	}
	return reader.Read(buf)
}

func (r *restartableAttachmentInput) cancel() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current != nil {
		r.current.Cancel()
	}
}

func (r *restartableAttachmentInput) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		return nil
	}
	err := r.current.Close()
	r.current = nil
	return err
}

func (r *restartableAttachmentInput) reset() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		return errors.New("terminal input is closed")
	}
	err := r.current.Close()
	r.current = nil
	if err != nil {
		return fmt.Errorf("close canceled terminal reader: %w", err)
	}
	if err := discardPendingInput(r.file); err != nil {
		return fmt.Errorf("discard buffered terminal input: %w", err)
	}
	r.current, err = uv.NewCancelReader(r.file)
	return err
}
