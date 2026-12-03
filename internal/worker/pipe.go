package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/session/execution"
)

type pipeExecution struct {
	input      *pipeInput
	cancelling atomic.Bool
}

type pipeReader struct {
	file    *os.File
	capture *execution.Capture
	done    chan string
	// waitingSince is when the reader began waiting for the pipe to produce
	// bytes, on the monotonic clock (see pipeNow). It is zero while the reader
	// holds bytes it has not yet handed to the capture, because then the pipe is
	// not what the drain is waiting on.
	waitingSince atomic.Int64
	// taken counts bytes read from the pipe and offered counts bytes the
	// capture accepted. The drain compares them with what the leader left.
	taken   atomic.Int64
	offered atomic.Int64
}

// afterPipeRead runs between a read returning and the reader leaving its
// wait; tests use it to hold a reader there.
var afterPipeRead = func() {}

// pipeReadChunk is the most a reader holds between a read and its offer.
const pipeReadChunk = 32 << 10

// owedAt is how many bytes the reader must hand to the capture before the
// drain may cut it off: everything it took or the pipe still holds when the
// leader exits. The chunk allowance covers a read that left the pipe but is
// not yet counted, so it can only overcount.
func (r *pipeReader) owedAt() int64 {
	// Sample the pipe first: a byte it held is then either still there or
	// already counted as taken by the time taken is read.
	pending := int64(pipePending(r.file))
	return r.taken.Load() + pending + pipeReadChunk
}

// consumed reports a reader parked on a pipe a read would block on, with
// every byte it took already in the capture. A pending EOF is not consumed.
func (r *pipeReader) consumed() bool {
	return r.waitingSince.Load() != 0 && !pipeReadable(r.file) && r.taken.Load() == r.offered.Load()
}

// pipeEpoch anchors the drain clock. Offsets from it come from the monotonic
// reading, so a wall clock step cannot shorten or stretch a silence window.
var pipeEpoch = time.Now()

// pipeNow is the monotonic offset from pipeEpoch. It is never zero, so zero can
// mean "not waiting".
func pipeNow() int64 { return int64(time.Since(pipeEpoch)) + 1 }

// silentFor reports how long the reader has waited on a silent pipe, counting
// no earlier than the start of the drain.
func (r *pipeReader) silentFor(drainStart time.Time) time.Duration {
	since := r.waitingSince.Load()
	if since == 0 {
		return 0
	}
	return time.Duration(pipeNow() - max(since, int64(drainStart.Sub(pipeEpoch))+1))
}

type childPipes struct {
	stdout, stderr, stdin *os.File
	childFiles            []*os.File
}

func openChildPipes(cmd *exec.Cmd, openStdin bool) (*childPipes, error) {
	p := &childPipes{}
	if err := p.open(cmd, openStdin); err != nil {
		p.close()
		return nil, fmt.Errorf("worker: open child pipes: %w", err)
	}
	return p, nil
}

func (p *childPipes) open(cmd *exec.Cmd, openStdin bool) error {
	var err error
	p.stdout, cmd.Stdout, err = p.openOutput()
	if err != nil {
		return err
	}
	p.stderr, cmd.Stderr, err = p.openOutput()
	if err != nil {
		return err
	}
	if !openStdin {
		return nil
	}
	read, write, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("open stdin: %w", err)
	}
	p.stdin, cmd.Stdin = write, read
	p.childFiles = append(p.childFiles, read)
	return nil
}

func (p *childPipes) openOutput() (*os.File, *os.File, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("open output pipe: %w", err)
	}
	p.childFiles = append(p.childFiles, write)
	return read, write, nil
}

func (p *childPipes) childStarted() {
	for _, file := range p.childFiles {
		_ = file.Close()
	}
	p.childFiles = nil
}

func (p *childPipes) close() {
	p.childStarted()
	for _, file := range []*os.File{p.stdout, p.stderr, p.stdin} {
		if file != nil {
			_ = file.Close()
		}
	}
}

func runPipe(cfg Config, sid protocol.SessionID, sockPath string) (int, error) {
	attempt, err := prepareExecution(cfg)
	if err != nil {
		return 0, err
	}
	defer func() { executionBoundary(cfg.Dir, "before_lifetime_release"); _ = attempt.Close() }()

	mode := cfg.Execution.Mode()
	w := &Worker{cfg: cfg, sid: sid, pipe: &pipeExecution{}, exited: make(chan struct{}), childEnded: make(chan struct{}), executionClients: newExecutionClients()}
	w.cmd = exec.Command(cfg.Command[0], cfg.Command[1:]...) //nolint:gosec // explicitly chosen execution argv
	w.cmd.Dir, w.cmd.Env = cfg.Cwd, cfg.Env
	w.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	code, err := w.runPipe(attempt, mode, sockPath)
	return code, workerExecutionError("pipe worker", err)
}

func (w *Worker) runPipe(attempt *execution.Attempt, mode, sockPath string) (int, error) {
	started := false
	defer func() {
		if !started {
			_ = finishUnstartedCapture(attempt, nil, *w.cfg.Execution)
		}
	}()
	if err := childExitSupported(); err != nil {
		return 0, err
	}
	p, err := openChildPipes(w.cmd, w.cfg.Execution.Stdin == execution.StdinOpen)
	if err != nil {
		return 0, err
	}
	defer p.close()
	if p.stdin != nil {
		if err := attempt.PrepareInput(); err != nil {
			return 0, workerExecutionError("initialize input evidence", err)
		}
	}
	readers, err := w.openPipeReaders(p)
	if err != nil {
		return 0, err
	}
	defer abortPipeCaptures(readers)
	build := buildPointer()
	executionBoundary(w.cfg.Dir, "before_spawn")
	if err := w.cmd.Start(); err != nil {
		return 0, fmt.Errorf("start %s: %w", w.cfg.Command[0], err)
	}
	started = true
	defer w.abortPipe()
	p.childStarted()
	// The start record and the metadata are independent durable writes, so
	// they share one flush round. publishPipe joins both before anything
	// becomes visible to the daemon.
	startRecorded := make(chan error, 1)
	go func() { startRecorded <- attempt.Started() }()
	meta := Meta{Build: build, Reservation: w.cfg.Reservation, ID: w.cfg.ID, PID: w.cmd.Process.Pid, Command: w.cfg.Command, Cwd: w.cfg.Cwd, State: StateDetached, CreatedAt: time.Now(), BootID: BootID(), Label: w.cfg.Label, ExecutionKind: mode}
	return w.serveStartedPipe(attempt, p, readers, sockPath, meta, startRecorded)
}

func (w *Worker) serveStartedPipe(attempt *execution.Attempt, p *childPipes, readers []*pipeReader, sockPath string, meta Meta, startRecorded <-chan error) (int, error) {
	ln, err := w.publishPipe(attempt, sockPath, meta, startRecorded)
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close(); _ = os.Remove(sockPath) }()
	if p.stdin != nil {
		w.pipe.input = newPipeInput(p.stdin, attempt, session.MaxInputBytes)
		defer w.pipe.input.stop()
	}
	readCtx, stopReaders := context.WithCancel(context.Background())
	defer stopReaders()
	for _, reader := range readers {
		go reader.read(readCtx)
	}
	servingDone := make(chan struct{})
	go func() { defer close(servingDone); w.acceptLoop(ln) }()
	defer w.stopExecutionServing(ln, servingDone)
	return w.finishPipe(attempt, readers, stopReaders, meta)
}

func (w *Worker) publishPipe(attempt *execution.Attempt, sockPath string, meta Meta, startRecorded <-chan error) (net.Listener, error) {
	metaErr := WriteMeta(w.cfg.Dir, meta)
	// Always receive, so the start record never outlives the attempt it uses.
	if err := <-startRecorded; err != nil {
		return nil, fmt.Errorf("record child start: %w", err)
	}
	executionBoundary(w.cfg.Dir, "after_spawn")
	if metaErr != nil {
		return nil, metaErr
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", sockPath, err)
	}
	if err := attempt.Published(); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("publish pipe worker: %w", err)
	}
	notifyPublished()
	return ln, nil
}

func (w *Worker) openPipeReaders(p *childPipes) ([]*pipeReader, error) {
	b := *w.cfg.Execution
	state := filepath.Dir(filepath.Dir(w.cfg.Dir))
	streams := b.Streams()
	captures, err := execution.OpenCaptures(state, b, streams)
	if err != nil {
		return nil, workerExecutionError("initialize pipe capture", err)
	}
	readers := make([]*pipeReader, 0, len(streams))
	for i, stream := range streams {
		file := p.stderr
		if stream == execution.StreamStdout {
			file = p.stdout
		}
		readers = append(readers, &pipeReader{file: file, capture: captures[i], done: make(chan string, 1)})
	}
	return readers, nil
}

func abortPipeCaptures(readers []*pipeReader) {
	for _, reader := range readers {
		reader.capture.Abort()
	}
}

func (r *pipeReader) read(ctx context.Context) {
	buf := make([]byte, pipeReadChunk)
	for {
		r.waitingSince.Store(pipeNow())
		n, err := r.file.Read(buf)
		afterPipeRead()
		r.waitingSince.Store(0)
		r.taken.Add(int64(n))
		if n != 0 && !r.capture.OfferExact(ctx, buf[:n]) {
			r.done <- pipeDrainCutoff
			return
		}
		r.offered.Add(int64(n))
		switch {
		case err == nil:
			continue
		case errors.Is(err, io.EOF):
			r.done <- "eof"
		case errors.Is(err, os.ErrClosed):
			r.done <- pipeDrainCutoff
		default:
			r.done <- "read_error"
		}
		return
	}
}

func (w *Worker) abortPipe() {
	if w.reaped {
		return
	}
	_, _ = w.deliverSignal(w.cfg.Execution.Reservation.Instance, "kill")
	_, _ = w.reapChild()
	w.finish(-1)
}

func (w *Worker) finishPipe(attempt *execution.Attempt, readers []*pipeReader, stopReaders context.CancelFunc, meta Meta) (int, error) {
	if err := observeChildExit(w.cmd.Process.Pid); err != nil {
		// Unblock any control awaiting completion while we still own the group.
		w.abortPipe()
		return -1, err
	}
	// The leader has exited but stays unreaped through the drain.
	close(w.childEnded)
	if w.pipe.input != nil {
		w.pipe.input.stopWriting()
	}
	reasons := drainPipe(readers, stopReaders, pipeDrainLimits{silence: ptyDrainTimeout, total: pipeDrainTotal, owed: pipeCaptureFlushBudget})
	state, err := w.reapChild()
	code := -1
	if state != nil {
		code = state.ExitCode()
	}
	w.finish(code)
	if err != nil {
		return code, err
	}
	ended := time.Now().UTC()
	result := execution.Result{Binding: *w.cfg.Execution, Termination: executionTermination(state, code), EndedAt: &ended, Capture: captureComplete}
	finishPipeCaptures(readers, reasons, &result)
	if err := attempt.Finish(result); err != nil {
		return code, workerExecutionError("record pipe result", err)
	}
	meta.State, meta.ExitCode, meta.ExitedAt = StateExited, &code, &ended
	if err := w.recordExit(meta); err != nil {
		return code, err
	}
	return code, nil
}

// finishPipeCaptures is the final save of every stream when a pipe job ends.
// It has its own budget, separate from the attachment flush.
func finishPipeCaptures(readers []*pipeReader, reasons []string, result *execution.Result) {
	finishPipeCapture(readers, reasons, result, pipeCaptureFlushBudget)
}

// finishPipeCapture closes every stream's capture side by side under one
// budget: each commits its own final manifest, so their sync rounds overlap
// instead of adding up. The result lists the streams in reader order.
func finishPipeCapture(readers []*pipeReader, reasons []string, result *execution.Result, budget time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	streams := make([]execution.StreamResult, len(readers))
	errs := make([]error, len(readers))
	var group sync.WaitGroup
	for index, reader := range readers {
		group.Go(func() { streams[index], errs[index] = reader.capture.Finish(ctx, reasons[index]) })
	}
	group.Wait()
	if errors.Join(errs...) != nil {
		abortPipeCaptures(readers)
		result.Capture, result.Streams = execution.CaptureNotRecorded, nil
		return
	}
	for _, stream := range streams {
		result.Streams = append(result.Streams, stream)
		if captureStatus(stream) != captureComplete {
			result.Capture = captureIncomplete
		}
	}
}

const pipeDrainCutoff = "drain_timeout"

// pipeCaptureFlushBudget bounds the final capture commit after the drain. A
// busy pipe job exits with up to the 1 MiB capture queue still to write, and
// on a loaded disk (load average 35 on the PC, #318) that commit took longer
// than the attachment flush budget: the worker then dropped the tail, recorded
// no capture, and left readers on a stream that never reached EOF. A variable
// so tests can shorten it.
var pipeCaptureFlushBudget = 30 * time.Second

// pipeDrainTotal bounds the drain of output written after the leader exits,
// so a descendant that keeps writing cannot hold the worker open. Output the
// leader left in its pipes is not cut by it: on a loaded disk the capture can
// still be committing the leader's last megabyte when this passes.
const pipeDrainTotal = 2 * time.Second

type pipeDrainLimits struct {
	// silence is how long a pipe may stay quiet after the leader exits before a
	// descendant holding it open is cut off. Time spent handing bytes already
	// read to the capture does not count as quiet.
	silence time.Duration
	// total bounds the drain once the leader's own output is in the capture.
	total time.Duration
	// owed bounds the wait for the leader's own output, which a stalled
	// capture could otherwise hold forever.
	owed time.Duration
}

// drainPipe waits for every descriptor at once, so each one is cut off by its
// own silence window and a busy stream cannot keep a silent one open.
func drainPipe(readers []*pipeReader, stopReaders context.CancelFunc, limits pipeDrainLimits) []string {
	start := time.Now()
	hard, cancel := context.WithTimeout(context.Background(), limits.total)
	defer cancel()
	owedLimit, cancelOwed := context.WithTimeout(context.Background(), max(limits.owed, limits.total))
	defer cancelOwed()
	var waiting sync.WaitGroup
	reasons := make([]string, len(readers))
	var abandoned atomic.Bool
	for index, reader := range readers {
		drain := pipeDrain{reader: reader, start: start, silence: limits.silence, owed: reader.owedAt(), hard: hard, owedLimit: owedLimit}
		waiting.Go(func() {
			reasons[index] = drain.result()
			if reasons[index] != pipeDrainCutoff {
				return
			}
			// Closing stops new reads. A read that already returned bytes is
			// still offered, so let the reader report before deciding.
			_ = reader.file.Close()
			reason, reported := drain.awaitReader()
			reasons[index] = reason
			if !reported {
				abandoned.Store(true)
			}
		})
	}
	waiting.Wait()
	// Cancel the offer of a reader whose capture never took its bytes, only
	// once no other reader is still handing output to its capture.
	if abandoned.Load() {
		stopReaders()
	}
	return reasons
}

// pipeDrain is one descriptor's drain after the leader exited.
type pipeDrain struct {
	reader    *pipeReader
	start     time.Time
	silence   time.Duration
	owed      int64
	hard      context.Context
	owedLimit context.Context
}

func (d pipeDrain) result() string {
	for {
		wait := d.silence - d.reader.silentFor(d.start)
		// A reader can look silent for a moment after its read returned. A pipe
		// with bytes queued or EOF pending is not silent, so only a pipe a read
		// would block on is cut.
		if wait <= 0 && !pipeReadable(d.reader.file) {
			return finishedOrCut(d.reader.done)
		}
		wait = max(wait, 10*time.Millisecond)
		timer := time.NewTimer(wait)
		select {
		case reason := <-d.reader.done:
			timer.Stop()
			return reason
		case <-d.hard.Done():
			timer.Stop()
			return d.afterBound()
		case <-timer.C:
		}
	}
}

// afterBound keeps waiting while the capture is still taking output the
// leader left, then cuts off whatever a descendant added.
func (d pipeDrain) afterBound() string {
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for d.reader.offered.Load() < d.owed && !d.reader.consumed() {
		select {
		case reason := <-d.reader.done:
			return reason
		case <-d.owedLimit.Done():
			return finishedOrCut(d.reader.done)
		case <-poll.C:
		}
	}
	return finishedOrCut(d.reader.done)
}

// awaitReader waits for a cut reader to report its end, which it does once
// any bytes it already read are offered. It reports false when the owed
// budget ran out first.
func (d pipeDrain) awaitReader() (string, bool) {
	select {
	case reason := <-d.reader.done:
		return reason, true
	case <-d.owedLimit.Done():
		return pipeDrainCutoff, false
	}
}

// finishedOrCut prefers a reason the reader already reported over a cutoff.
func finishedOrCut(done <-chan string) string {
	select {
	case reason := <-done:
		return reason
	default:
		return pipeDrainCutoff
	}
}
