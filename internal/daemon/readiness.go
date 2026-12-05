package daemon

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
)

type daemonReadiness struct {
	ctx      context.Context
	expected int32
	active   atomic.Int32
	setup    atomic.Bool
}

func (r *daemonReadiness) ready() bool {
	return r.ctx.Err() == nil && r.setup.Load() && r.active.Load() == r.expected
}

func (r *daemonReadiness) listener(listener net.Listener) (net.Listener, func()) {
	if r == nil {
		return listener, func() {}
	}
	start, stop := r.check()
	return &readinessListener{Listener: listener, start: start}, stop
}

func (r *daemonReadiness) check() (start, stop func()) {
	var once sync.Once
	var listening atomic.Bool
	return func() {
			once.Do(func() {
				listening.Store(true)
				r.active.Add(1)
			})
		}, func() {
			if listening.Load() {
				r.active.Add(-1)
			}
		}
}

type readinessListener struct {
	net.Listener
	start func()
}

func (l *readinessListener) Accept() (net.Conn, error) {
	l.start()
	return l.Listener.Accept() //nolint:wrapcheck // the listener owner adds its own error context
}

func configuredListeners(control, ssh, https uint16, addresses int) int32 {
	count := 1 // Unix
	if control != 0 {
		count += max(addresses, 1)
	}
	if ssh != 0 {
		count += max(addresses, 1)
	}
	if https != 0 {
		count++
	}
	return int32(count) //nolint:gosec // addresses is the local machine's discovered addresses
}
