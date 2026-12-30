package worker

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/shaul/mesh/internal/session"
)

// Processes start and end all the time. None of them may leave it open
// whether a session is over.
func TestSessionLifeIsCertainWhileProcessesComeAndGo(t *testing.T) {
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_ = exec.Command("/usr/bin/true").Run()
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	dir := filepath.Join(t.TempDir(), "7K3D")
	for range 500 {
		if life, doubt := ObserveWorkers().Session(dir, session.CommandProcess{}); life != LifeGone {
			t.Fatalf("session without a worker = %d %q", life, doubt)
		}
	}
}
