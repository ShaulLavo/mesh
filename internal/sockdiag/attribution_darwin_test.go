//go:build darwin

package sockdiag

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"testing"
)

func TestDarwinLibprocIPv4AndIPv6Ownership(t *testing.T) {
	ctx := context.Background()
	self := os.Getpid()
	info, alive, err := DarwinProcessBirth(self)
	if err != nil || !alive || info.PID != self || (info.StartSec == 0 && info.StartUsec == 0) {
		t.Fatalf("DarwinProcessBirth(%d) = %+v, alive=%v, err=%v", self, info, alive, err)
	}

	for _, tc := range []struct {
		name    string
		network string
		address string
		wantIP  netip.Addr
	}{
		{name: "ipv4-loopback", network: "tcp4", address: "127.0.0.1:0", wantIP: netip.MustParseAddr("127.0.0.1")},
		{name: "ipv6-loopback", network: "tcp6", address: "[::1]:0", wantIP: netip.IPv6Loopback()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen(tc.network, tc.address)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			port := ln.Addr().(*net.TCPAddr).Port

			verified, err := VerifyManagedListeners(ctx, port, func() ([]int, error) {
				pids, found, err := DarwinSessionProcesses(self, info.StartSec, info.StartUsec)
				if err != nil {
					return nil, err
				}
				if !found {
					return nil, errors.New("process missing")
				}
				return pids, nil
			})
			if err != nil {
				t.Fatalf("VerifyManagedListeners(%s port %d): %v", tc.name, port, err)
			}
			if !verified.Own || verified.Address.Addr() != tc.wantIP || int(verified.Address.Port()) != port || verified.Identity == 0 {
				t.Fatalf("unexpected verified listener: %+v", verified)
			}
		})
	}
}

func TestDarwinLibprocRefusesForeignAndIncompleteObservation(t *testing.T) {
	ctx := context.Background()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port

	// 1. Wrong process birth time (simulating PID recycling) refuses attribution.
	self := os.Getpid()
	info, alive, err := DarwinProcessBirth(self)
	if err != nil || !alive {
		t.Fatalf("DarwinProcessBirth: alive=%v err=%v", alive, err)
	}
	pids, found, err := DarwinSessionProcesses(self, info.StartSec+12345, info.StartUsec)
	if err != nil || found || len(pids) != 0 {
		t.Fatalf("recycled birth should not match: pids=%v found=%v err=%v", pids, found, err)
	}

	// 2. Missing birth evidence returns ErrIncompleteObservation.
	if _, _, err := DarwinSessionProcesses(self, 0, 0); !errors.Is(err, ErrIncompleteObservation) {
		t.Fatalf("missing birth = %v, want ErrIncompleteObservation", err)
	}

	// 3. Empty worker PID list refuses attribution (never assumes owned).
	if _, err := VerifyManagedListeners(ctx, port, func() ([]int, error) { return nil, nil }); !errors.Is(err, ErrIncompleteObservation) {
		t.Fatalf("empty worker PIDs = %v, want ErrIncompleteObservation", err)
	}

	// 4. Unreadable process descriptor error refuses attribution.
	obs := defaultDarwinObserver()
	obs.processSocks = func(int) ([]DarwinSocket, bool, error) {
		return nil, true, ErrIncompleteObservation
	}
	if _, err := obs.attribute(ctx, port, func() ([]int, error) { return []int{self}, nil }); !errors.Is(err, ErrIncompleteObservation) {
		t.Fatalf("incomplete fd read = %v, want ErrIncompleteObservation", err)
	}

	// 5. Foreign listener on target port is rejected as ListenerFault.
	foreignObs := defaultDarwinObserver()
	foreignObs.processSocks = func(pid int) ([]DarwinSocket, bool, error) {
		if pid == self {
			return nil, true, nil
		}
		return []DarwinSocket{{PID: pid, FD: 5, Address: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)), GenCnt: 999}}, true, nil
	}
	sockets, err := foreignObs.attribute(ctx, port, func() ([]int, error) { return []int{self}, nil })
	if err != nil {
		t.Fatalf("foreignObs.attribute: %v", err)
	}
	var fault ListenerFault
	if _, err := VerifyAttributedListeners(port, sockets); !errors.As(err, &fault) {
		t.Fatalf("foreign holder = %v, want ListenerFault", err)
	}
}

func TestDarwinLibprocDetectsSocketReplacementOnSamePort(t *testing.T) {
	ctx := context.Background()
	self := os.Getpid()
	ln1, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln1.Addr().(*net.TCPAddr).Port
	first, err := VerifyManagedListeners(ctx, port, func() ([]int, error) { return []int{self}, nil })
	if err != nil {
		_ = ln1.Close()
		t.Fatalf("first VerifyManagedListeners: %v", err)
	}
	if err := ln1.Close(); err != nil {
		t.Fatal(err)
	}

	// Rebind the exact same address and port inside the same process.
	ln2, err := net.Listen("tcp4", first.Address.String())
	if err != nil {
		t.Fatalf("rebind %s: %v", first.Address, err)
	}
	defer func() { _ = ln2.Close() }()
	second, err := VerifyManagedListeners(ctx, port, func() ([]int, error) { return []int{self}, nil })
	if err != nil {
		t.Fatalf("second VerifyManagedListeners: %v", err)
	}
	if first.Identity == 0 || second.Identity == 0 || first.Identity == second.Identity {
		t.Fatalf("socket replacement did not change kernel identity: first=%d second=%d", first.Identity, second.Identity)
	}
}

func freeDarwinPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func onlyThisProcess() ([]int, error) { return []int{os.Getpid()}, nil }

func verifyWithObserver(obs darwinObserver, port int) (AttributedListener, error) {
	sockets, err := obs.attribute(context.Background(), port, onlyThisProcess)
	if err != nil {
		return AttributedListener{}, err
	}
	return VerifyAttributedListeners(port, sockets)
}

func TestDarwinRefusesPortHeldByAnotherUser(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "[::1]:0"} {
		t.Run(address, func(t *testing.T) { refusesUnreadableListener(t, address) })
	}
}

// The sockets of another user's process can't be read, but they accept.
func refusesUnreadableListener(t *testing.T, address string) {
	t.Helper()
	ln, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	obs := defaultDarwinObserver()
	obs.processSocks = func(int) ([]DarwinSocket, bool, error) { return nil, true, nil }

	_, err = verifyWithObserver(obs, ln.Addr().(*net.TCPAddr).Port)
	var fault ListenerFault
	if !errors.As(err, &fault) {
		t.Fatalf("unreadable holder = %v, want ListenerFault", err)
	}
}

func TestDarwinFreePortHasNoListener(t *testing.T) {
	if _, err := verifyWithObserver(defaultDarwinObserver(), freeDarwinPort(t)); !errors.Is(err, ErrNoListener) {
		t.Fatalf("free port = %v, want ErrNoListener", err)
	}
}

func TestDarwinUnansweredCheckIsIncomplete(t *testing.T) {
	obs := defaultDarwinObserver()
	obs.accepts = func(context.Context, netip.AddrPort) (bool, error) { return false, os.ErrDeadlineExceeded }
	if _, err := verifyWithObserver(obs, freeDarwinPort(t)); !errors.Is(err, ErrIncompleteObservation) {
		t.Fatalf("unanswered check = %v, want ErrIncompleteObservation", err)
	}
}

func TestDarwinServerThatStartsDuringTheCheckIsOwned(t *testing.T) {
	obs := defaultDarwinObserver()
	port := freeDarwinPort(t)
	started := false
	obs.accepts = func(context.Context, netip.AddrPort) (bool, error) {
		started = true
		return true, nil
	}
	obs.processSocks = func(pid int) ([]DarwinSocket, bool, error) {
		if !started || pid != os.Getpid() {
			return nil, true, nil
		}
		return []DarwinSocket{{PID: pid, FD: 5, Address: netip.AddrPortFrom(netip.IPv6Loopback(), uint16(port)), GenCnt: 7}}, true, nil
	}
	listener, err := verifyWithObserver(obs, port)
	if err != nil || !listener.Own || listener.Identity != 7 {
		t.Fatalf("server started during the check = %+v, %v", listener, err)
	}
}
