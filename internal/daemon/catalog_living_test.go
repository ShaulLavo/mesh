package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shaul/mesh/internal/paths"
	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/session/execution"
	"github.com/shaul/mesh/internal/storage"
	"github.com/shaul/mesh/internal/worker"
)

// livingWorker is a real process with a session worker's arguments and, like
// a worker, one child: the session's command.
type livingWorker struct {
	process *exec.Cmd
	command int
}

func startLivingWorker(t *testing.T, dir string) *livingWorker {
	t.Helper()
	// The shell runs the file its second argument names, so the process has
	// exactly the arguments a worker has.
	scripts := t.TempDir()
	script := "sleep 600 &\necho $!\nwait\n"
	if err := os.WriteFile(filepath.Join(scripts, "session-worker"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	process := &exec.Cmd{Path: "/bin/sh", Dir: scripts,
		Args:        []string{"mesh", "session-worker", "--id", filepath.Base(dir), "--dir", dir},
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true}}
	output, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	w := &livingWorker{process: process}
	t.Cleanup(w.kill)
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if w.command, err = strconv.Atoi(strings.TrimSpace(line)); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *livingWorker) kill() {
	if w.process == nil {
		return
	}
	_ = syscall.Kill(-w.process.Process.Pid, syscall.SIGKILL)
	_ = w.process.Wait()
	w.process = nil
}

// staleSocket leaves the socket a killed worker leaves: it refuses.
func staleSocket(t *testing.T, dir string) {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: paths.Socket(dir), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	_ = listener.Close()
}

func answeringSocket(t *testing.T, dir string) {
	t.Helper()
	listener, err := net.Listen("unix", paths.Socket(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
}

// fullSocket is a worker that accepts nothing while others wait for it. Linux
// answers the next connection with EAGAIN, macOS with ECONNREFUSED.
func fullSocket(t *testing.T, dir string) {
	t.Helper()
	address := &unix.SockaddrUnix{Name: paths.Socket(dir)}
	listener := testSocket(t)
	if err := unix.Bind(listener, address); err != nil {
		t.Fatal(err)
	}
	if err := unix.Listen(listener, 1); err != nil {
		t.Fatal(err)
	}
	for range 64 {
		client := testSocket(t)
		if err := unix.SetNonblock(client, true); err != nil {
			t.Fatal(err)
		}
		if err := unix.Connect(client, address); err != nil {
			t.Logf("full queue answers %v", err)
			return
		}
	}
	t.Fatal("the socket queue never filled")
}

func testSocket(t *testing.T) int {
	t.Helper()
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

type livingFixture struct {
	catalog   *Catalog
	lifecycle *lifecycle
	dir       string
	meta      worker.Meta
}

const livingID = "7K3D"

func newLivingFixture(t *testing.T) *livingFixture {
	t.Helper()
	root := compactSocketTempDir(t)
	store, err := storage.Open(t.Context(), filepath.Join(t.TempDir(), "mesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	host := catalogTestHost(time.Now())
	catalog, err := NewCatalog(CatalogConfig{SessionsDir: root, Host: host, Store: store, Probe: newUnixWorkerProbe(), BootID: worker.BootID})
	if err != nil {
		t.Fatal(err)
	}
	f := &livingFixture{catalog: catalog, dir: filepath.Join(root, livingID)}
	f.lifecycle = mustLifecycle(t, lifecycleConfig{Catalog: catalog, Connector: failingLifecycleConnector(), Host: host, SessionsDir: root})
	f.meta = catalogTestMeta(livingID, worker.StateDetached, worker.BootID())
	f.meta.CreatedAt = time.Now()
	return f
}

func (f *livingFixture) write(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := worker.WriteMeta(f.dir, f.meta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "output"), []byte("work"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *livingFixture) state(t *testing.T) storage.SessionState {
	t.Helper()
	if err := f.catalog.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	stored, err := f.catalog.Get(t.Context(), livingID)
	if err != nil {
		t.Fatal(err)
	}
	return stored.State
}

func (f *livingFixture) remove(ctx context.Context) error {
	_, err := f.lifecycle.remove(ctx, protocol.Control{Type: protocol.TypeRemove, RequestID: "remove", SessionID: livingID})
	return err
}

// requireKept checks that a session whose worker runs neither looks over nor
// can be removed, from scan to scan.
func (f *livingFixture) requireKept(t *testing.T) {
	t.Helper()
	for range 2 {
		if state := f.state(t); state != storage.StateRunning && state != storage.StateDetached {
			t.Fatalf("a session whose worker runs is %s", state)
		}
	}
	if err := f.remove(t.Context()); err == nil {
		t.Fatal("removed a session whose worker runs")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "output")); err != nil {
		t.Fatalf("output of a living session: %v", err)
	}
}

// requireRetired checks that a session whose recorded exit is older than the
// history kept is cleaned up by itself once its worker is gone.
func (f *livingFixture) requireRetired(t *testing.T) {
	t.Helper()
	if err := f.catalog.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired session directory: %v", err)
	}
}

func (f *livingFixture) requireRemovable(t *testing.T) {
	t.Helper()
	if state := f.state(t); state != storage.StateInterrupted && state != storage.StateExited {
		t.Fatalf("a session without a worker is %s", state)
	}
	if err := f.remove(t.Context()); err != nil {
		t.Fatalf("remove a session without a worker: %v", err)
	}
	if _, err := os.Stat(f.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed session directory: %v", err)
	}
}

// No record, however wrong, ends a session whose worker runs, whether the
// worker answers, refuses or has a full queue. Once the worker is gone, the
// same record no longer keeps the session.
func TestCatalogNeverEndsASessionWhoseWorkerRuns(t *testing.T) {
	code, long := 0, time.Now().Add(-30*24*time.Hour)
	records := map[string]func(*worker.Meta){
		"correct":                   func(*worker.Meta) {},
		"no PID":                    func(m *worker.Meta) { m.PID = 0 },
		"attachment without a time": func(m *worker.Meta) { m.LastAttachedAt = &time.Time{} },
		"another session's ID":      func(m *worker.Meta) { m.ID = "0THR" },
		"live with an exit code":    func(m *worker.Meta) { m.ExitCode = &code },
		"interrupted":               func(m *worker.Meta) { m.State = worker.StateInterrupted },
		"a complete exit":           func(m *worker.Meta) { m.State, m.ExitCode, m.ExitedAt = worker.StateExited, &code, &long },
		"an exit of a label": func(m *worker.Meta) {
			m.State, m.ExitCode, m.ExitedAt, m.Label = worker.StateExited, &code, &long, "serve /dev"
		},
		"an earlier boot":            func(m *worker.Meta) { m.BootID = "previous-boot" },
		"a job without a terminal":   func(m *worker.Meta) { m.ExecutionKind = execution.KindPipe },
		"another process as command": func(m *worker.Meta) { m.PID = 1 << 30 },
	}
	sockets := map[string]func(*testing.T, string){"answering": answeringSocket, "refusing": staleSocket, "full": fullSocket}
	for record, damage := range records {
		for socket, listen := range sockets {
			t.Run(record+"/"+socket, func(t *testing.T) {
				f := newLivingFixture(t)
				f.write(t)
				living := startLivingWorker(t, f.dir)
				listen(t, f.dir)
				if first := f.state(t); first != storage.StateDetached {
					t.Fatalf("session with a correct record is %s", first)
				}
				damage(&f.meta)
				f.write(t)
				f.requireKept(t)
				living.kill()
				switch {
				case socket == "answering":
				case f.meta.ExitedAt != nil:
					f.requireRetired(t)
				default:
					f.requireRemovable(t)
				}
			})
		}
	}
}

// Files beside the record say no more than the record does.
func TestCatalogKeepsALivingSessionWhoseDirectoryIsDamaged(t *testing.T) {
	for name, damage := range map[string]func(string) error{
		"torn record":   func(dir string) error { return os.WriteFile(paths.Meta(dir), []byte("{"), 0o600) },
		"no record":     func(dir string) error { return os.Remove(paths.Meta(dir)) },
		"launch marker": func(dir string) error { return os.WriteFile(paths.Launching(dir), nil, 0o600) },
		"forget marker": func(dir string) error { return os.WriteFile(paths.Forgotten(dir), nil, 0o600) },
		"forgotten torn": func(dir string) error {
			return errors.Join(os.WriteFile(paths.Forgotten(dir), nil, 0o600), os.Remove(paths.Meta(dir)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLivingFixture(t)
			f.write(t)
			startLivingWorker(t, f.dir)
			staleSocket(t, f.dir)
			f.state(t)
			if err := damage(f.dir); err != nil {
				t.Fatal(err)
			}
			f.requireKept(t)
		})
	}
}

// A refused socket and a missing worker do not end a session whose command
// still runs. The refusal has to say which process to end.
func TestCatalogKeepsASessionWhoseCommandOutlivesItsWorker(t *testing.T) {
	f := newLivingFixture(t)
	command := exec.Command("sleep", "600")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { _ = command.Process.Kill(); _ = command.Wait() }
	t.Cleanup(stop)
	f.meta.PID, f.meta.ProcessBirth = command.Process.Pid, worker.CaptureProcessBirth(command.Process.Pid)
	if f.meta.ProcessBirth == nil {
		t.Fatal("missing birth of the fixture's command")
	}
	f.write(t)
	staleSocket(t, f.dir)
	f.requireKept(t)
	if err := f.remove(t.Context()); err == nil || !strings.Contains(err.Error(), "process "+strconv.Itoa(f.meta.PID)) {
		t.Fatalf("refusal = %v, want the process to end", err)
	}
	listed, err := json.Marshal(f.listed(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(listed), `"unknownReason":"its worker is gone`) {
		t.Fatalf("listed session = %s, want the reason", listed)
	}
	stop()
	f.requireRemovable(t)
}

func (f *livingFixture) listed(t *testing.T) protocol.SessionInfo {
	t.Helper()
	stored, err := f.catalog.Get(t.Context(), livingID)
	if err != nil {
		t.Fatal(err)
	}
	info := sessionInfo(stored)
	f.lifecycle.addRecoveryInfo(&info, true)
	return info
}
