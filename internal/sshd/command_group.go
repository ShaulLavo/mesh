package sshd

import (
	"errors"
	"sync"
	"time"
)

var errServerStopping = errors.New("the Mesh daemon is stopping")

// commandGroup counts the commands one server runs, so its stop can wait for
// them. A command that arrives after the stop began is refused.
type commandGroup struct {
	mu      sync.Mutex
	stopped bool
	running sync.WaitGroup
}

func (g *commandGroup) begin() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return false
	}
	g.running.Add(1)
	return true
}

func (g *commandGroup) done() { g.running.Done() }

// stop reports whether every command ended within budget.
func (g *commandGroup) stop(budget time.Duration) bool {
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
	ended := make(chan struct{})
	go func() { defer close(ended); g.running.Wait() }()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-ended:
		return true
	case <-timer.C:
		return false
	}
}
