package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/sshd"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// The status byte a helper sends once it has read a request. Before it, no
// command can have started, so a client may safely try again or connect
// directly; after sshOwnerAccepted the helper owns the outcome.
const (
	sshOwnerAccepted byte = 'A'
	sshOwnerFallback byte = 'F'
)

const (
	sshListenerFD = 3 + iota
	sshFirstRequestFD
)

// RunSSHHelper serves the listener and first connection inherited from the
// daemon. FileListener and FileConn take close-on-exec duplicates. Only the
// daemon owns the filesystem entry.
func RunSSHHelper(ctx context.Context) error {
	socket := os.NewFile(sshListenerFD, "SSH listener")
	request := os.NewFile(sshFirstRequestFD, "SSH request")
	listener, err := net.FileListener(socket)
	_ = socket.Close()
	if err != nil {
		_ = request.Close()
		return fmt.Errorf("inherit SSH listener: %w", err)
	}
	defer listener.Close() //nolint:errcheck // inherited socket
	first, err := net.FileConn(request)
	_ = request.Close()
	if err != nil {
		return fmt.Errorf("inherit SSH connection: %w", err)
	}
	local, socketOK := listener.(*net.UnixListener)
	client, clientOK := first.(*net.UnixConn)
	state, err := paths.StateDirPath()
	if err != nil || !socketOK || !clientOK {
		_ = first.Close()
		return errors.Join(err, errors.New("SSH helper requires local daemon sockets and state"))
	}
	return serveSSHHelper(ctx, local, client, state)
}

func serveSSHHelper(ctx context.Context, listener *net.UnixListener, first *net.UnixConn, state string) error {
	ctx, cancel := context.WithCancel(ctx)
	pool := &sshCommandPool{ctx: ctx, entries: make(map[sshPoolKey]*sshPoolEntry), dial: dialMeshSSHWithKey}
	var handlers sync.WaitGroup
	defer func() {
		cancel()
		handlers.Wait()
		pool.connecting.Wait()
		pool.expire(time.Now(), true)
		pool.setups.Wait()
		pool.lifetimes.Wait()
	}()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	slots := make(chan struct{}, 32)
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	admitSSHHelper(ctx, first, state, pool, slots, &handlers, &last)
	for {
		pool.expire(time.Now(), false)
		if len(slots) == 0 && time.Since(time.Unix(0, last.Load())) >= sshPoolIdle {
			return nil
		}
		_ = listener.SetDeadline(time.Now().Add(time.Second))
		conn, err := listener.AcceptUnix()
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			continue
		}
		if err != nil {
			return fmt.Errorf("accept local SSH command: %w", err)
		}
		last.Store(time.Now().UnixNano())
		admitSSHHelper(ctx, conn, state, pool, slots, &handlers, &last)
	}
}

func admitSSHHelper(ctx context.Context, conn *net.UnixConn, state string, pool *sshCommandPool, slots chan struct{}, handlers *sync.WaitGroup, last *atomic.Int64) {
	if err := validateSSHPeer(conn); err != nil {
		_ = conn.Close()
		return
	}
	select {
	case slots <- struct{}{}:
		handlers.Go(func() { serveSSHHelperConn(ctx, conn, state, pool, slots, last) })
	default:
		// Every slot holds a running command; this one runs on its own connection.
		handlers.Go(func() { refuseSSHHelper(conn) })
	}
}

// refuseSSHHelper reads the request before answering. Closing a socket with
// unread data resets it, and the client would lose the fallback answer.
func refuseSSHHelper(conn *net.UnixConn) {
	defer conn.Close() //nolint:errcheck // refusal is best effort
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	files, err := receiveSSHFiles(conn)
	closeSSHFiles(files)
	var request sshHelperRequest
	if err == nil {
		_ = json.NewDecoder(io.LimitReader(conn, 300<<10)).Decode(&request)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, _ = conn.Write([]byte{sshOwnerFallback})
}

func serveSSHHelperConn(ctx context.Context, conn *net.UnixConn, state string, pool *sshCommandPool, slots chan struct{}, last *atomic.Int64) {
	defer func() { _ = conn.Close(); last.Store(time.Now().UnixNano()); <-slots }()
	accepted := false
	accept := func() bool {
		if accepted {
			return true
		}
		_ = conn.SetWriteDeadline(time.Now().Add(sshOwnerTimeout))
		_, err := conn.Write([]byte{sshOwnerAccepted})
		accepted = err == nil
		return accepted
	}
	result := handleSSHHelper(ctx, conn, state, pool, accept)
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if result.fallback {
		_, _ = conn.Write([]byte{sshOwnerFallback})
		return
	}
	accept()
	_ = json.NewEncoder(conn).Encode(result)
}

// sshControlBufferSize covers the largest control message a sender can pass.
// Darwin installs every received descriptor before it truncates the control
// copy, so a buffer sized for exactly three would leak any extra descriptors
// into this process with no way to close them. Darwin rejects control data
// over MCLBYTES (2048) at send time; Linux closes what does not fit.
const sshControlBufferSize = 2048

func receiveSSHFiles(conn *net.UnixConn) ([]*os.File, error) {
	control := make([]byte, sshControlBufferSize)
	_, count, flags, _, err := conn.ReadMsgUnix(make([]byte, 1), control)
	if err != nil {
		return nil, fmt.Errorf("receive SSH stream descriptors: %w", err)
	}
	messages, err := unix.ParseSocketControlMessage(control[:count])
	if err != nil {
		return nil, fmt.Errorf("parse SSH stream descriptors: %w", err)
	}
	// Collect rights from every message before rejecting anything, so a bad
	// message never strands descriptors that arrived in a later one.
	var files []*os.File
	var parseErr error
	for _, message := range messages {
		rights, err := unix.ParseUnixRights(&message)
		if err != nil {
			parseErr = err
			continue
		}
		files = appendSSHFiles(files, rights)
	}
	if parseErr != nil {
		closeSSHFiles(files)
		return nil, fmt.Errorf("parse SSH stream rights: %w", parseErr)
	}
	if len(files) != 3 || flags&unix.MSG_CTRUNC != 0 {
		closeSSHFiles(files)
		return nil, errors.New("SSH connection owner requires three private pipe descriptors")
	}
	if err := validateSSHFiles(files); err != nil {
		closeSSHFiles(files)
		return nil, err
	}
	return files, nil
}

func validateSSHFiles(files []*os.File) error {
	for index, file := range files {
		if err := validateSSHFile(file, index == 0); err != nil {
			return err
		}
	}
	return nil
}

func validateSSHFile(file *os.File, input bool) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return fmt.Errorf("inspect SSH stream: %w", err)
	}
	var stat unix.Stat_t
	var flags int
	var inspectErr error
	err = raw.Control(func(fd uintptr) {
		inspectErr = unix.Fstat(int(fd), &stat)
		if inspectErr == nil {
			flags, inspectErr = unix.FcntlInt(fd, unix.F_GETFL, 0)
		}
	})
	if err != nil || inspectErr != nil {
		return errors.Join(err, inspectErr)
	}
	mode := unix.O_WRONLY
	if input {
		mode = unix.O_RDONLY
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFIFO || flags&unix.O_ACCMODE != mode {
		return errors.New("SSH streams must be private pipes with stdin read-only and outputs write-only")
	}
	return nil
}

func appendSSHFiles(files []*os.File, rights []int) []*os.File {
	for _, fd := range rights {
		unix.CloseOnExec(fd)
		// These descriptors are private pipes, never the caller's terminal or files.
		_ = unix.SetNonblock(fd, true)
		files = append(files, os.NewFile(uintptr(fd), "ssh-command-stream"))
	}
	return files
}

func closeSSHFiles(files []*os.File) {
	for _, file := range files {
		_ = file.Close()
	}
}

func handleSSHHelper(parent context.Context, conn *net.UnixConn, state string, pool *sshCommandPool, accept func() bool) sshHelperResult {
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	files, err := receiveSSHFiles(conn)
	if err != nil {
		return sshHelperResult{Code: 1, Error: err.Error()}
	}
	defer closeSSHFiles(files)
	var request sshHelperRequest
	decoder := json.NewDecoder(io.LimitReader(conn, 300<<10))
	if err := decoder.Decode(&request); err != nil {
		return sshHelperResult{Code: 1, Error: err.Error()}
	}
	run, err := sshd.ParseRunRequest(request.Run)
	if err != nil || request.Port == 0 {
		return sshHelperResult{Code: 1, Error: fmt.Sprintf("invalid SSH launch request: %v", err)}
	}
	ticket, err := pool.admit(request.Host, state, request.Port) //nolint:contextcheck // The dial belongs to the pool, independently of this command.
	if errors.Is(err, errSSHPoolFull) {
		return sshHelperResult{fallback: true}
	}
	if err != nil {
		return sshHelperResult{Code: 1, Error: err.Error()}
	}
	if !accept() {
		pool.release(ticket.key, ticket.entry)
		return sshHelperResult{}
	}
	_ = conn.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	signals := make(chan ssh.Signal, 4)
	controlDone := make(chan struct{})
	go func() { defer close(controlDone); readSSHSignals(decoder, signals, cancel) }()
	defer func() { _ = conn.CloseRead(); <-controlDone }()
	stop := context.AfterFunc(ctx, func() { closeSSHFiles(files) })
	defer stop()
	lease, release, err := ticket.wait(ctx)
	if err != nil {
		return sshHelperResult{Code: 1, Error: err.Error()}
	}
	channel, err := openSSHPipeChannel(ctx, lease)
	if sshTransportLost(ctx, err) {
		lease, release, channel, err = reopenSSHPipeChannel(ctx, pool, lease, release, request, state)
	}
	if release != nil {
		defer release()
	}
	if err != nil {
		return sshHelperResult{Code: 1, Error: err.Error()}
	}
	return runSSHPipes(ctx, lease, channel, run, files, signals)
}

func openSSHPipeChannel(ctx context.Context, lease *sshCommandLease) (*ssh.Session, error) {
	channel, err := lease.setup(ctx, lease.NewSession)
	if err != nil {
		return nil, fmt.Errorf("open SSH channel: %w", err)
	}
	return channel, nil
}

// sshTransportLost reports a channel open that failed because the shared
// transport is gone, rather than a refusal from the destination. No exec was
// sent, so one retry on a fresh transport cannot run the command twice.
func sshTransportLost(ctx context.Context, err error) bool {
	var refused *ssh.OpenChannelError
	return err != nil && ctx.Err() == nil && !errors.As(err, &refused) && !errors.Is(err, errSSHPoolFull)
}

func reopenSSHPipeChannel(ctx context.Context, pool *sshCommandPool, lease *sshCommandLease, release func(), request sshHelperRequest, state string) (*sshCommandLease, func(), *ssh.Session, error) {
	pool.forget(lease.key, lease.entry)
	release()
	fresh, release, err := pool.acquire(ctx, request.Host, state, request.Port)
	if err != nil {
		return nil, nil, nil, err
	}
	channel, err := openSSHPipeChannel(ctx, fresh)
	return fresh, release, channel, err
}

func readSSHSignals(decoder *json.Decoder, signals chan<- ssh.Signal, cancel context.CancelFunc) {
	defer cancel()
	for {
		var value ssh.Signal
		if decoder.Decode(&value) != nil {
			return
		}
		select {
		case signals <- value:
		default:
		}
	}
}

func runSSHPipes(ctx context.Context, client *sshCommandLease, channel *ssh.Session, request sshd.RunRequest, files []*os.File, signals <-chan ssh.Signal) sshHelperResult {
	defer channel.Close() //nolint:errcheck // Wait supplies the result
	if err := ctx.Err(); err != nil {
		return sshHelperResult{Code: 1, Error: err.Error()}
	}
	stop := context.AfterFunc(ctx, func() { _ = channel.Close() })
	defer stop()
	input, err := channel.StdinPipe()
	if err != nil {
		return sshHelperResult{Code: 1, Error: err.Error()}
	}
	channel.Stdout, channel.Stderr = files[1], files[2]
	payload, _ := json.Marshal(request)
	if _, err := client.setup(ctx, func() (*ssh.Session, error) { return startSSHPipe(ctx, channel, payload) }); err != nil {
		return sshHelperResult{Code: 1, Error: fmt.Sprintf("start SSH command: %v", err)}
	}
	inputDone := make(chan struct{})
	go func() { defer close(inputDone); _, _ = io.Copy(input, files[0]); _ = input.Close() }()
	defer func() { _ = files[0].Close(); <-inputDone }()
	done := make(chan struct{})
	relayDone := make(chan struct{})
	go func() { defer close(relayDone); relaySSHPipeSignals(channel, signals, done) }()
	err = channel.Wait()
	close(done)
	<-relayDone
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		return sshHelperResult{Code: exit.ExitStatus()}
	}
	if err != nil {
		return sshHelperResult{Code: 1, Error: fmt.Sprintf("SSH connection ended: %v", err)}
	}
	return sshHelperResult{}
}

func startSSHPipe(ctx context.Context, channel *ssh.Session, payload []byte) (*ssh.Session, error) {
	if err := ctx.Err(); err != nil {
		return channel, fmt.Errorf("SSH launch canceled: %w", err)
	}
	return channel, channel.Start("run " + string(payload)) //nolint:wrapcheck // caller adds the launch context
}

func relaySSHPipeSignals(channel *ssh.Session, signals <-chan ssh.Signal, done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case value := <-signals:
			_ = channel.Signal(value)
		}
	}
}
