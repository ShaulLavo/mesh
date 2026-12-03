package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/x/xpty"
	"github.com/shaul/mesh/internal/agentresume"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	"github.com/shaul/mesh/internal/release"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/session/execution"
	"github.com/shaul/mesh/internal/socketclose"
	terminalstate "github.com/shaul/mesh/internal/terminal"
	"github.com/shaul/mesh/internal/updategate"
	"path/filepath"
)

// ringSize is how much recent output a session keeps for replay. Past this,
// a reattaching client gets a gap instead of a seamless continuation.
const ringSize = 4 << 20

const (
	// Bound both emulator allocation and the rendered snapshot a peer can ask
	// us to create. The cell limit permits conventional large terminals while
	// keeping a single resize from consuming unbounded memory.
	maxTerminalDimension = 2048
	maxTerminalCells     = 256 << 10
	maxSnapshotPayload   = protocol.MaxPayload - len(protocol.SessionID{})

	// A full PTY read is 32 KiB, so the byte limit normally wins after 128
	// frames. The frame limit also bounds queues made of tiny writes. Control
	// frames use reserved slots and never compete with terminal data.
	outboundQueueFrameLimit = 256
	outboundControlReserve  = 8
	outboundDataFrameSize   = 32 << 10
	// A full replay consumes ringSize. One extra PTY frame lets live output join
	// that replay before the first queued frame finishes writing.
	outboundQueueByteLimit = ringSize + outboundDataFrameSize

	// Only the attachment writer waits on the socket, so this deadline cannot
	// delay PTY reads.
	attachmentWriteTimeout = 5 * time.Second
	// A command can exit before Spawn's readiness probe becomes the real attach.
	// Keep the completed worker available long enough for that second dial.
	firstAttachTimeout = 5 * time.Second

	// After the session leader exits, the pump gets a short window to consume
	// bytes already buffered by the PTY. A descendant that inherited the slave
	// cannot keep the worker alive beyond this window.
	ptyDrainTimeout = 250 * time.Millisecond

	// Input is normally tiny, but a paste can fill the kernel's PTY buffer when
	// the child stops reading. Bound what remains in user space so the session
	// can still process detach and control frames.
	inputQueueFrameLimit = 256
	inputQueueByteLimit  = 8 << 20
)

// A per-frame deadline alone lets many slow writes extend shutdown for
// minutes. Bound the complete flush too. A variable so tests can shorten it.
var finalFlushTimeout = 5 * time.Second

func validateTerminalSize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return fmt.Errorf("dimensions must be positive, got %dx%d", cols, rows)
	}
	if cols > maxTerminalDimension || rows > maxTerminalDimension {
		return fmt.Errorf("dimensions %dx%d exceed the per-axis limit of %d", cols, rows, maxTerminalDimension)
	}
	if cols > maxTerminalCells/rows {
		return fmt.Errorf("dimensions %dx%d exceed the cell limit of %d", cols, rows, maxTerminalCells)
	}
	return nil
}

// Config describes the session a worker should host.
type Config struct {
	Reservation        *session.Reservation
	Execution          *execution.Binding
	ID                 string
	HostID             string
	Dir                string
	Command            []string
	Cwd                string
	Env                []string
	Cols               int
	Rows               int
	AwaitInitialAttach bool
	RecoveredFrom      string
	Label              string
}

// Worker owns one PTY and serves clients over a Unix socket.
type Worker struct {
	operationMu      sync.Mutex
	capture          *execution.Capture
	captureReason    string
	pipe             *pipeExecution
	executionClients *executionClients
	cfg              Config
	sid              protocol.SessionID
	pty              xpty.Pty
	cmd              *exec.Cmd
	ring             *session.Ring
	screen           terminalstate.Screen
	now              func() time.Time
	metaMu           sync.Mutex

	observeProcess   processObserver
	checkpointMu     sync.Mutex
	checkpointWriter *recovery.Writer
	checkpointStop   chan struct{}
	checkpointDone   chan struct{}
	recoveryState    recovery.Record
	agentMu          sync.Mutex
	// agentsClosed, under agentMu, refuses new agent invocations once shutdown
	// has closed and joined the current one.
	agentsClosed    bool
	agentInvocation *agentInvocation
	agentExpected   *agentresume.Recipe
	agentReaders    sync.WaitGroup
	agentCaller     func(net.Conn, int) error
	agentHookCaller func(net.Conn, int) error

	// mu orders ring delivery, attachment ownership, and shutdown. A client
	// attaching mid-write cannot miss bytes, and finish cannot race a new writer
	// or terminal output queued after session.exit.
	mu          sync.Mutex
	client      *attachment
	attachments map[*attachment]struct{}
	nesting     map[net.Conn]protocol.SessionIdentity
	nestReaders sync.WaitGroup
	input       *inputRelay
	// agentInput holds keyed acknowledgments of input written by an agent
	// while no person was attached, and attempt makes them durable.
	agentInput *terminalInput
	attempt    *execution.Attempt
	finished   bool
	// hibernating keeps the agent recipe active through the stop, and turns
	// away attachments that would otherwise land on a session mid-shutdown.
	hibernating bool
	// hibernationWrite is held from a hibernation claim until its marker is
	// durable, so the exit record never lands ahead of a claimed marker.
	hibernationWrite sync.Mutex
	// hibernationClosed, under hibernationWrite, refuses new hibernation
	// claims once exit recording has begun, even if reaping failed.
	hibernationClosed bool
	// attachClosed, under mu, refuses new attachments once the exit record's
	// snapshot is about to be taken, so none can change it unrecorded.
	attachClosed bool
	// childEnded closes once the command has ended: for a terminal after its
	// output drained, for a pipe job when the leader exits, before the drain.
	// It comes before the exit is recorded. Stop acknowledgments and refused
	// input wait on it.
	childEnded chan struct{}
	// stopForHibernation replaces kill in tests, whose fake PIDs must never
	// receive a real signal.
	stopForHibernation func()
	pumpStopped        bool
	lastOutputAt       time.Time
	lastAttachedAt     time.Time
	// reaped is set once Process.Wait has returned. After that the PID is the
	// kernel's to reuse, so signalling it — or its negation, now that the child
	// is a real process group leader — can land on an unrelated process.
	reaped         bool
	writers        sync.WaitGroup
	killResponders sync.WaitGroup
	attachOnce     sync.Once
	attached       chan struct{}

	exitOnce sync.Once
	exited   chan struct{}
	pumpDone chan struct{}
	exitCode int
}

type attachment struct {
	conn               net.Conn
	w                  *protocol.Writer
	sid                protocol.SessionID
	containingSessions []protocol.SessionIdentity
	nestingSupported   bool
	queue              chan outboundFrame
	done               chan struct{}

	queueMu       sync.Mutex
	payloadFrames int
	payloadBytes  int
	closed        bool
	closeOnce     sync.Once
}

// outboundFrame holds its control message by pointer. Control is nearly 1 KiB,
// and every attachment's queue reserves a slot per frame it may hold.
type outboundFrame struct {
	kind       protocol.Kind
	seq        uint64
	payload    []byte
	control    *protocol.Control
	closeAfter bool
}

type inputRelay struct {
	worker *Worker
	queue  chan inputFrame
	done   chan struct{}

	queueMu      sync.Mutex
	queuedFrames int
	queuedBytes  int
	closed       bool
	stopOnce     sync.Once
	wg           sync.WaitGroup
}

type inputFrame struct {
	owner   *attachment
	payload []byte
}

func newInputRelay(worker *Worker) *inputRelay {
	relay := &inputRelay{
		worker: worker,
		queue:  make(chan inputFrame, inputQueueFrameLimit),
		done:   make(chan struct{}),
	}
	relay.wg.Add(1)
	go relay.writeLoop()
	return relay
}

func (r *inputRelay) enqueue(owner *attachment, payload []byte) bool {
	frame := inputFrame{owner: owner, payload: bytes.Clone(payload)}
	r.queueMu.Lock()
	defer r.queueMu.Unlock()
	if r.closed || r.queuedFrames >= inputQueueFrameLimit || len(frame.payload) > inputQueueByteLimit-r.queuedBytes {
		return false
	}
	select {
	case r.queue <- frame:
		r.queuedFrames++
		r.queuedBytes += len(frame.payload)
		return true
	default:
		return false
	}
}

// reserve takes queue room for one write of size bytes, or reports that the
// relay is closed or full. A reservation is committed or cancelled exactly
// once, so an acknowledgment is published only for bytes that have a place
// in the queue.
func (r *inputRelay) reserve(size int) bool {
	r.queueMu.Lock()
	defer r.queueMu.Unlock()
	if r.closed || r.queuedFrames >= inputQueueFrameLimit || size > inputQueueByteLimit-r.queuedBytes {
		return false
	}
	r.queuedFrames++
	r.queuedBytes += size
	return true
}

// commitReserved queues a reserved write. Reserved frames never exceed the
// queue's capacity, so the send cannot block.
func (r *inputRelay) commitReserved(owner *attachment, payload []byte) {
	r.queue <- inputFrame{owner: owner, payload: bytes.Clone(payload)}
}

func (r *inputRelay) cancelReserved(size int) {
	r.queueMu.Lock()
	r.queuedFrames--
	r.queuedBytes -= size
	r.queueMu.Unlock()
}

func (r *inputRelay) release(frame inputFrame) {
	r.queueMu.Lock()
	r.queuedFrames--
	r.queuedBytes -= len(frame.payload)
	r.queueMu.Unlock()
}

func (r *inputRelay) writeLoop() {
	defer r.wg.Done()
	for {
		select {
		case frame := <-r.queue:
			if !r.deliver(frame) {
				r.stop()
				return
			}
		case <-r.done:
			return
		}
	}
}

// deliver writes one frame to the PTY and reports whether the relay can go
// on. A frame without an owner is acknowledged agent input: it was admitted
// before anyone attached, so it is written regardless.
func (r *inputRelay) deliver(frame inputFrame) bool {
	if frame.owner != nil && !r.worker.ownsAttachment(frame.owner) {
		r.release(frame)
		return true
	}
	_, err := r.worker.pty.Write(frame.payload)
	r.release(frame)
	if err == nil {
		return true
	}
	// A PTY rejects writes once its child is gone, which can happen before the
	// exit is recorded. The exit frame then ends this attachment; dropping it
	// here would discard output and the exit status still queued for it.
	if frame.owner != nil && !r.worker.exitFollows(frame.owner) {
		r.worker.mu.Lock()
		r.worker.dropLocked(frame.owner, "")
		r.worker.mu.Unlock()
	}
	return false
}

func (r *inputRelay) stop() {
	r.stopOnce.Do(func() {
		r.queueMu.Lock()
		r.closed = true
		close(r.done)
		r.queueMu.Unlock()
	})
}

func (r *inputRelay) close() {
	r.stop()
	r.wg.Wait()
}

func newAttachment(conn net.Conn, sid protocol.SessionID) *attachment {
	return &attachment{
		conn:  conn,
		w:     protocol.NewWriter(conn),
		sid:   sid,
		queue: make(chan outboundFrame, outboundQueueFrameLimit+outboundControlReserve),
		done:  make(chan struct{}),
	}
}

// startLocked registers the writer before it starts. w.mu must be held so
// finish can prevent new writers before waiting for the existing set.
func (a *attachment) startLocked(w *Worker) {
	if w.attachments == nil {
		w.attachments = make(map[*attachment]struct{})
	}
	w.attachments[a] = struct{}{}
	w.writers.Add(1)
	go a.writeLoop(w)
}

// enqueueData takes its own copy because the PTY pump reuses its read buffer.
// It never waits for the socket or for queue capacity.
func (a *attachment) enqueueData(seq uint64, payload []byte) bool {
	return a.enqueuePayload(protocol.KindData, seq, bytes.Clone(payload), outboundDataFrameSize, false)
}

// enqueuePayload takes ownership of payload; nothing may modify it afterwards.
func (a *attachment) enqueuePayload(kind protocol.Kind, seq uint64, payload []byte, maxFrameSize int, allowEmpty bool) bool {
	if len(payload) == 0 && !allowEmpty {
		return true
	}

	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	if a.closed || len(payload) > maxFrameSize || a.payloadFrames >= outboundQueueFrameLimit || len(payload) > outboundQueueByteLimit-a.payloadBytes {
		return false
	}

	f := outboundFrame{
		kind:    kind,
		seq:     seq,
		payload: payload,
	}
	select {
	case a.queue <- f:
		a.payloadFrames++
		a.payloadBytes += len(payload)
		return true
	default:
		return false
	}
}

// enqueueSnapshot takes ownership of payload.
func (a *attachment) enqueueSnapshot(payload []byte) bool {
	// A snapshot is one frame so a client commits its resume sequence only
	// after Reader has received the complete repaint.
	return a.enqueuePayload(protocol.KindSnapshot, 0, payload, maxSnapshotPayload, true)
}

// enqueueDataChunks takes ownership of payload and queues subslices of it, so
// a full replay is held once rather than copied again frame by frame.
func (a *attachment) enqueueDataChunks(seq uint64, payload []byte) bool {
	for len(payload) > 0 {
		n := min(len(payload), outboundDataFrameSize)
		if !a.enqueuePayload(protocol.KindData, seq, payload[:n:n], outboundDataFrameSize, false) {
			return false
		}
		seq += uint64(n)
		payload = payload[n:]
	}
	return true
}

// enqueueControl uses capacity reserved from data frames. Controls retain FIFO
// order with already accepted output, including when the data queue is full.
func (a *attachment) enqueueControl(msg protocol.Control, closeAfter bool) bool {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	if a.closed {
		return false
	}
	select {
	case a.queue <- outboundFrame{
		kind:       protocol.KindControl,
		control:    &msg,
		closeAfter: closeAfter,
	}:
		return true
	default:
		return false
	}
}

func (a *attachment) writeLoop(w *Worker) {
	defer func() {
		a.close()
		w.mu.Lock()
		delete(w.attachments, a)
		if w.client == a {
			w.client = nil
		}
		w.mu.Unlock()
		w.recordAttachment()
		w.writers.Done()
	}()

	for {
		select {
		case f := <-a.queue:
			err := a.write(f)
			a.releasePayload(f)
			if err != nil || f.closeAfter {
				return
			}
		case <-a.done:
			return
		}
	}
}

func (a *attachment) releasePayload(f outboundFrame) {
	if f.kind != protocol.KindData && f.kind != protocol.KindSnapshot {
		return
	}
	a.queueMu.Lock()
	a.payloadFrames--
	a.payloadBytes -= len(f.payload)
	a.queueMu.Unlock()
}

func (a *attachment) write(f outboundFrame) error {
	_ = a.conn.SetWriteDeadline(time.Now().Add(attachmentWriteTimeout))
	defer a.conn.SetWriteDeadline(time.Time{}) //nolint:errcheck // connection may already be closed

	switch f.kind {
	case protocol.KindControl:
		return a.w.WriteControlMsg(*f.control)
	case protocol.KindData:
		return a.w.WriteData(a.sid, f.seq, f.payload)
	case protocol.KindSnapshot:
		return a.w.WriteSnapshot(a.sid, f.payload)
	default:
		return fmt.Errorf("worker: unsupported outbound frame kind %d", f.kind)
	}
}

func (a *attachment) close() {
	a.closeOnce.Do(func() {
		a.queueMu.Lock()
		a.closed = true
		close(a.done)
		a.queueMu.Unlock()
		// Late client input left unread would reset the connection (Linux) or
		// drop the output and exit frame already written to it (macOS).
		socketclose.DiscardQueued(a.conn)
		_ = a.conn.Close()
	})
}

// Run hosts the session until its process exits. It returns the process exit
// code.
func buildPointer() *release.Build { build := release.Current(); return &build }

func Run(cfg Config) (int, error) {
	if err := updategate.Check(filepath.Dir(filepath.Dir(cfg.Dir))); err != nil {
		return 0, err
	}
	if len(cfg.Command) == 0 {
		return 0, errors.New("worker: no command")
	}
	sockPath := paths.Socket(cfg.Dir)
	if err := paths.ValidateSocketPath(sockPath); err != nil {
		return 0, fmt.Errorf("worker: %w", err)
	}
	sid, err := protocol.NewSessionID(cfg.ID)
	if err != nil {
		return 0, err
	}
	if cfg.Cols <= 0 {
		cfg.Cols = 80
	}
	if cfg.Rows <= 0 {
		cfg.Rows = 24
	}
	if cfg.Env == nil {
		cfg.Env = os.Environ()
	}
	hostID, err := workerHostID(cfg)
	if err != nil {
		return 0, err
	}
	cfg.HostID = hostID
	cfg.Env = withSessionIdentity(cfg.Env, hostID, sid.String())
	// An empty exec.Cmd.Dir inherits the worker's directory. Resolve that same
	// value now so durable metadata can report where the session actually began.
	if cfg.Cwd == "" {
		cfg.Cwd, _ = os.Getwd()
	}
	if cfg.Execution != nil && cfg.Execution.Mode() != execution.KindPTY {
		return runPipe(cfg, sid, sockPath)
	}
	if err := validateTerminalSize(cfg.Cols, cfg.Rows); err != nil {
		return 0, fmt.Errorf("worker: invalid terminal size: %w", err)
	}

	attempt, err := prepareExecution(cfg)
	if err != nil {
		return 0, err
	}
	if attempt != nil {
		defer func() { executionBoundary(cfg.Dir, "before_lifetime_release"); _ = attempt.Close() }()
	}
	var capture *execution.Capture
	childStarted := false
	defer func() {
		if attempt != nil && !childStarted {
			_ = finishUnstartedCapture(attempt, capture, *cfg.Execution)
		}
	}()
	if attempt != nil {
		if err := childExitSupported(); err != nil {
			return 0, err
		}
		// Keyed terminal input records its acknowledgments here. Prepare it
		// before the child starts, so a failure is an honest unstarted result.
		if err := attempt.PrepareInput(); err != nil {
			return 0, fmt.Errorf("worker: prepare terminal input: %w", err)
		}
		capture, err = execution.OpenCapture(filepath.Dir(filepath.Dir(cfg.Dir)), *cfg.Execution, execution.KindPTY)
		if err != nil {
			return 0, fmt.Errorf("worker: initialize capture: %w", err)
		}
	}
	if capture != nil {
		defer func() { _, _ = capture.Finish(context.Background(), "interrupted") }()
	}
	pty, err := newWorkerPTY(cfg.Cols, cfg.Rows)
	if err != nil {
		return 0, fmt.Errorf("worker: open pty: %w", err)
	}
	defer pty.Close() //nolint:errcheck // best effort on shutdown

	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...) //nolint:gosec // running the user's explicit session command is this worker's purpose; no shell is used
	cmd.Dir = cfg.Cwd
	cmd.Env = cfg.Env
	// Give the child its own session with the PTY slave as its controlling
	// terminal. Without this the line discipline has no foreground process
	// group to signal, so ctrl+c, ctrl+z and ctrl+\ are inert bytes and an
	// interactive shell reports that it cannot set the terminal process group.
	// xpty assigns the slave to the child's stdin, so Ctty 0 names it, and
	// Setctty requires Setsid because only a session leader may acquire one.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	// Complete build identity before the child can await worker registration.
	build := buildPointer()
	if err := startSession(pty, cmd); err != nil {
		return 0, fmt.Errorf("worker: start %s: %w", cfg.Command[0], err)
	}
	childStarted = true
	// xpty retains the parent's slave descriptor after Start. Closing that copy
	// lets the master report EOF when the child closes its descriptors.
	if p, ok := pty.(interface{ Slave() *os.File }); ok {
		_ = p.Slave().Close()
	}

	w := &Worker{
		cfg:            cfg,
		capture:        capture,
		sid:            sid,
		pty:            pty,
		cmd:            cmd,
		ring:           session.NewRing(ringSize),
		screen:         terminalstate.NewScreen(cfg.Cols, cfg.Rows),
		now:            time.Now,
		observeProcess: defaultProcessObserver,
		exited:         make(chan struct{}),
		childEnded:     make(chan struct{}),
		pumpDone:       make(chan struct{}),
		attached:       make(chan struct{}),
		attempt:        attempt,
	}

	meta := Meta{
		Build:         build,
		Reservation:   cfg.Reservation,
		ProcessBirth:  captureProcessBirth(cmd.Process.Pid),
		ID:            cfg.ID,
		PID:           cmd.Process.Pid,
		Command:       cfg.Command,
		Cwd:           cfg.Cwd,
		State:         StateRunning,
		CreatedAt:     time.Now(),
		BootID:        BootID(),
		RecoveredFrom: cfg.RecoveredFrom,
		Label:         cfg.Label,
	}
	if err := WriteMeta(cfg.Dir, meta); err != nil {
		return 0, err
	}

	_ = os.Remove(sockPath) // a stale socket from a dead worker is not a conflict
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return 0, fmt.Errorf("worker: listen on %s: %w", sockPath, err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()
	if attempt != nil {
		if err := attempt.Published(); err != nil {
			return 0, fmt.Errorf("worker: publish execution socket: %w", err)
		}
	} else if err := os.Remove(paths.Launching(cfg.Dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("worker: publish session %s: %w", cfg.ID, err)
	}
	notifyPublished()

	go w.pump()
	w.startRecovery()
	if attempt != nil {
		w.executionClients = newExecutionClients()
		servingDone := make(chan struct{})
		go func() { defer close(servingDone); w.acceptLoop(ln) }()
		defer w.stopExecutionServing(ln, servingDone)
	} else {
		go w.acceptLoop(ln)
	}

	state, waitErr := w.waitChild()
	code := 0
	if state != nil {
		code = state.ExitCode()
	} else if waitErr != nil {
		code = -1
	}
	w.drainPTY()
	close(w.childEnded)
	// Close hibernation and wait for a claim already writing its marker
	// before the outcome is recorded.
	w.hibernationWrite.Lock()
	w.hibernationClosed = true
	w.hibernationWrite.Unlock()
	w.mu.Lock()
	hibernating := w.hibernating
	w.mu.Unlock()
	// A hibernated session's screen is already in its checkpoint, and holding
	// the exit for a first viewer would stall the stop that asked for it.
	if cfg.AwaitInitialAttach && !hibernating {
		w.waitForFirstAttachment()
	}
	w.mu.Lock()
	w.attachClosed = true
	w.mu.Unlock()
	// Record the outcome before announcing it. A client that returns on the
	// exit frame must find the final recovery checkpoint, the scrollback and
	// the exited metadata already written, and no later write in the session
	// directory. Stop acknowledgments follow the command's end instead. Agent handlers are joined
	// first, so a provider's closing update lands in the final checkpoint.
	w.closeAgents()
	w.stopRecovery()
	now := time.Now()
	meta.State = StateExited
	meta.ExitCode = &code
	meta.ExitedAt = &now
	// The ring is memory. Without this, `mesh logs` on an exited session finds
	// only the worker's own diagnostics and returns nothing, which reads as
	// "the command printed nothing" rather than "the output is gone".
	if err := w.flushScrollback(cfg.Dir); err != nil {
		log.Printf("worker: retain scrollback: %v", err)
	}
	if err := w.recordExit(meta); err != nil {
		log.Printf("worker: record exit: %v", err)
	}
	w.finish(code)
	_ = w.pty.Close()
	w.closeInput()
	if attempt != nil {
		if waitErr != nil {
			return code, fmt.Errorf("worker: durable termination unavailable: %w", waitErr)
		}
		ended := now.UTC()
		executionBoundary(cfg.Dir, "before_capture_finish")
		summary, captureErr := capture.Finish(context.Background(), w.finalCaptureReason())
		if captureErr != nil {
			return code, fmt.Errorf("worker: finalize capture: %w", captureErr)
		}
		result := execution.Result{Binding: *cfg.Execution, Termination: executionTermination(state, code), EndedAt: &ended, Capture: captureStatus(summary), Streams: []execution.StreamResult{summary}}
		executionBoundary(cfg.Dir, "before_result")
		if err := attempt.Finish(result); err != nil {
			return code, fmt.Errorf("worker: publish durable result: %w", err)
		}
		executionBoundary(cfg.Dir, "after_result")
	}
	return code, nil
}

func (w *Worker) waitForFirstAttachment() {
	timer := time.NewTimer(firstAttachTimeout)
	defer timer.Stop()
	select {
	case <-w.attached:
	case <-timer.C:
	}
}

func (w *Worker) drainPTY() {
	timer := time.NewTimer(ptyDrainTimeout)
	defer timer.Stop()
	select {
	case <-w.pumpDone:
		return
	case <-timer.C:
		// This lock orders the cutoff against a chunk that has returned from
		// Read. Either pump commits the chunk first, or it sees pumpStopped and
		// discards it. No data can enter the queue behind session.exit.
		w.mu.Lock()
		w.pumpStopped = true
		w.captureReason = "drain_timeout"
		w.mu.Unlock()
		_ = w.pty.Close()
		<-w.pumpDone
	}
}

// pump moves PTY output into the ring and out to the attached client.
func (w *Worker) pump() {
	defer close(w.pumpDone)
	buf := make([]byte, 32*1024)
	for {
		n, err := w.pty.Read(buf)
		if n > 0 && !w.commitPTYChunk(buf[:n]) {
			return
		}
		if err != nil {
			w.recordCaptureClosure(err)
			return
		}
	}
}

func (w *Worker) resize(cols, rows int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.resizeLocked(cols, rows)
}

func (w *Worker) enqueueInput(owner *attachment, payload []byte) bool {
	w.mu.Lock()
	if w.finished || w.client != owner {
		w.mu.Unlock()
		return false
	}
	if w.input == nil {
		w.input = newInputRelay(w)
	}
	relay := w.input
	w.mu.Unlock()
	return relay.enqueue(owner, payload)
}

// hasExited reports whether the command already ended and finish has started
// handing its exit frame to the attached client.
func (w *Worker) hasExited() bool {
	select {
	case <-w.exited:
		return true
	default:
		return false
	}
}

// inputExitWait bounds how long refused input waits for the command's exit to
// be recorded before its client is dropped as stuck.
var inputExitWait = finalFlushTimeout

// exitFollows reports whether the command's exit follows shortly after input
// for owner was refused. Only the current owner waits: a replaced client is
// already being detached by its writer. Once the child has ended, finish is
// certain to queue the exit frame, however long recording the exit takes.
func (w *Worker) exitFollows(owner *attachment) bool {
	w.mu.Lock()
	owned := w.client == owner || w.finished
	w.mu.Unlock()
	if !owned {
		return false
	}
	ended := w.childEnded
	if ended == nil {
		ended = w.exited
	}
	timer := time.NewTimer(inputExitWait)
	defer timer.Stop()
	select {
	case <-ended:
		return true
	case <-timer.C:
		return false
	}
}

func (w *Worker) ownsAttachment(owner *attachment) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.finished && w.client == owner
}

func (w *Worker) closeInput() {
	w.mu.Lock()
	relay := w.input
	w.mu.Unlock()
	if relay != nil {
		relay.close()
	}
}

// resizeLocked keeps the PTY and rendered screen at the same dimensions.
// w.mu must be held so resize stays ordered with PTY output.
func (w *Worker) resizeLocked(cols, rows int) error {
	if err := w.pty.Resize(cols, rows); err != nil {
		return fmt.Errorf("resize PTY: %w", err)
	}
	w.screen.Resize(cols, rows)
	return nil
}

// finish records the exit code once and tells the attached client.
func (w *Worker) finish(code int) {
	w.exitOnce.Do(func() {
		w.mu.Lock()
		w.finished = true
		w.exitCode = code
		close(w.exited)
		c := w.client
		if c != nil {
			if !c.enqueueControl(protocol.Control{
				Type:      protocol.TypeExit,
				SessionID: w.cfg.ID,
				ExitCode:  &code,
				Reason:    protocol.ReasonExited,
			}, true) {
				w.dropLocked(c, "")
			}
		}
		w.mu.Unlock()
		w.closeNesting()
		w.closeAgents()
		w.waitForWriters()
		w.killResponders.Wait()
	})
}

func (w *Worker) waitForWriters() {
	done := make(chan struct{})
	go func() {
		w.writers.Wait()
		close(done)
	}()

	timer := time.NewTimer(finalFlushTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
	}

	w.mu.Lock()
	attachments := make([]*attachment, 0, len(w.attachments))
	for a := range w.attachments {
		attachments = append(attachments, a)
	}
	w.mu.Unlock()
	for _, a := range attachments {
		a.close()
	}
	<-done
}

func (w *Worker) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		if w.executionClients != nil {
			w.executionClients.serve(w, conn)
			continue
		}
		go w.serve(conn)
	}
}

// dropLocked disowns c if it is still the current client. w.mu must be held.
func (w *Worker) dropLocked(c *attachment, reason string) {
	if w.client != c {
		return
	}
	w.client = nil
	if reason != "" {
		if c.enqueueControl(protocol.Control{
			Type:      protocol.TypeDetach,
			SessionID: w.cfg.ID,
			Reason:    reason,
		}, true) {
			// Stop accepting input from the old owner while its writer flushes
			// the detach notice and closes the connection.
			_ = c.conn.SetReadDeadline(time.Now())
			return
		}
	}
	c.close()
}

// flushScrollback writes what the ring still holds to the session log, so the
// output survives the process that produced it. Bounded by ringSize, matching
// the replay window a live client would have been given.
//
// A host reboot or a killed worker still loses it: invariant 5 already says
// Mesh does not pretend to resurrect RAM.
func (w *Worker) flushScrollback(dir string) error {
	scrollback := w.ring.Last(ringSize)
	if len(scrollback) == 0 {
		return nil
	}
	file, err := os.OpenFile(paths.Log(dir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	if _, err := file.Write(scrollback); err != nil {
		_ = file.Close()
		return fmt.Errorf("write scrollback: %w", err)
	}
	return file.Close()
}

// recordAttachment keeps meta.json honest about whether anyone is watching, so
// a session someone walked away from is distinguishable from one in use.
//
// It never moves a session that has already recorded its outcome: the exit path
// writes meta too, and resurrecting an exited session as detached would be far
// worse than a stale label.
func (w *Worker) recordAttachment() {
	w.metaMu.Lock()
	defer w.metaMu.Unlock()
	meta, err := ReadMeta(w.cfg.Dir)
	if err != nil {
		return
	}
	if meta.State != StateRunning && meta.State != StateDetached {
		return
	}
	w.mu.Lock()
	attached, lastAttachedAt := w.client != nil, w.lastAttachedAt
	w.mu.Unlock()
	want := StateDetached
	if attached {
		want = StateRunning
	}
	if meta.State == want && (lastAttachedAt.IsZero() || meta.LastAttachedAt != nil && meta.LastAttachedAt.Equal(lastAttachedAt)) {
		return
	}
	if want == StateDetached && meta.State != StateDetached {
		detachedAt := w.currentTime().UTC().Round(0)
		meta.DetachedAt = &detachedAt
	}
	if want == StateRunning {
		meta.DetachedAt = nil
	}
	meta.State = want
	if !lastAttachedAt.IsZero() {
		meta.LastAttachedAt = &lastAttachedAt
	}
	if err := WriteMeta(w.cfg.Dir, meta); err != nil {
		log.Printf("worker: record attachment: %v", err)
	}
}

func (w *Worker) recordExit(meta Meta) error {
	w.metaMu.Lock()
	defer w.metaMu.Unlock()
	w.mu.Lock()
	lastAttachedAt := w.lastAttachedAt
	w.mu.Unlock()
	if !lastAttachedAt.IsZero() {
		meta.LastAttachedAt = &lastAttachedAt
	}
	return WriteMeta(w.cfg.Dir, meta)
}

func (w *Worker) commitPTYChunk(data []byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pumpStopped {
		return false
	}
	if w.capture != nil {
		w.capture.Offer(data)
	}
	seq := w.ring.Head()
	// Ring first: replay and the attached client must not depend on the
	// terminal emulator having digested the chunk. The emulator is a
	// snapshot aid; the ring is the session's record of what happened.
	_, _ = w.ring.Write(data)
	_, _ = w.screen.Write(data)
	w.lastOutputAt = w.currentTime()
	if c := w.client; c != nil {
		if !c.enqueueData(seq, data) {
			w.dropLocked(c, "")
		}
	}
	return true
}
