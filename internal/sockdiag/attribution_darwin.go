//go:build darwin

package sockdiag

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"syscall"
	"time"
)

const darwinLoopbackDialTimeout = 250 * time.Millisecond

type darwinObserver struct {
	euid         func() uint32
	listPIDs     func() ([]int, error)
	processBirth func(int) (DarwinProcessInfo, bool, error)
	processSocks func(int) ([]DarwinSocket, bool, error)
	accepts      func(context.Context, netip.AddrPort) (bool, error)
}

func defaultDarwinObserver() darwinObserver {
	return darwinObserver{
		euid:         func() uint32 { return uint32(os.Geteuid()) }, //nolint:gosec // effective UID is non-negative
		listPIDs:     DarwinListAllPIDs,
		processBirth: DarwinProcessBirth,
		processSocks: DarwinProcessTCPListeners,
		accepts:      darwinAccepts,
	}
}

func attributedListeners(ctx context.Context, port int, processes func() ([]int, error)) ([]AttributedListener, error) {
	return defaultDarwinObserver().attribute(ctx, port, processes)
}

// attribute reports the listeners held by the app and by this user's other
// processes. The sockets of another user can't be read, so a port that nobody
// readable holds is tried with a connection.
//
// Beside a listener of the app, another user's listener on the port is harmless:
// macOS refuses an ordinary user's bind that overlaps another user's address, and
// a connection goes to the most specific address, which is the app's.
//
// netstat can't answer this. Since macOS 27 the kernel gives an empty socket
// table, without an error, to processes started by an ad-hoc signed program such
// as the Mesh daemon.
func (o darwinObserver) attribute(ctx context.Context, port int, processes func() ([]int, error)) ([]AttributedListener, error) {
	sockets, err := o.readable(ctx, port, processes)
	if err != nil || holdsPort(sockets, port) {
		return sockets, err
	}
	address, accepted, err := o.acceptingLoopback(ctx, port)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrIncompleteObservation, err)
	}
	if !accepted {
		return sockets, nil
	}
	// The app may have begun to listen after the first look.
	sockets, err = o.readable(ctx, port, processes)
	if err != nil || holdsPort(sockets, port) {
		return sockets, err
	}
	return append(sockets, AttributedListener{Address: address}), nil
}

func holdsPort(sockets []AttributedListener, port int) bool {
	return slices.ContainsFunc(sockets, func(socket AttributedListener) bool {
		return int(socket.Address.Port()) == port
	})
}

func (o darwinObserver) acceptingLoopback(ctx context.Context, port int) (netip.AddrPort, bool, error) {
	for _, host := range []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1}), netip.IPv6Loopback()} {
		address := netip.AddrPortFrom(host, uint16(port)) //nolint:gosec // validated 1..65535
		accepted, err := o.accepts(ctx, address)
		if err != nil || accepted {
			return address, accepted, err
		}
	}
	return netip.AddrPort{}, false, nil
}

// Only a refusal proves that nobody listens.
func darwinAccepts(ctx context.Context, address netip.AddrPort) (bool, error) {
	dialer := net.Dialer{Timeout: darwinLoopbackDialTimeout}
	connection, err := dialer.DialContext(ctx, "tcp", address.String())
	if errors.Is(err, syscall.ECONNREFUSED) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check for a listener on %s: %w", address, err)
	}
	_ = connection.Close()
	return true, nil
}

func (o darwinObserver) readable(ctx context.Context, port int, processes func() ([]int, error)) ([]AttributedListener, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("sockdiag: darwin attribution canceled: %w", err)
	}
	workerPIDs, err := processes()
	if err != nil {
		return nil, fmt.Errorf("sockdiag: list managed worker processes: %w", err)
	}
	if len(workerPIDs) == 0 {
		return nil, ErrIncompleteObservation
	}
	uid := o.euid()
	workerSet := make(map[int]struct{}, len(workerPIDs))
	ownGen := make(map[uint64]struct{})
	var sockets []AttributedListener

	for _, pid := range workerPIDs {
		workerSet[pid] = struct{}{}
		info, alive, err := o.processBirth(pid)
		if err != nil {
			return nil, err
		}
		if !alive {
			continue
		}
		if info.UID != uid {
			return nil, fmt.Errorf("%w: worker process %d uid %d does not match daemon uid %d", ErrIncompleteObservation, pid, info.UID, uid)
		}
		held, alive, err := o.processSocks(pid)
		if err != nil {
			return nil, err
		}
		if !alive {
			continue
		}
		for _, sock := range held {
			ownGen[sock.GenCnt] = struct{}{}
			sockets = append(sockets, AttributedListener{
				Address:  sock.Address,
				Own:      true,
				Identity: sock.GenCnt,
			})
		}
	}

	// Inspect all other same-UID processes for listeners on the target port.
	allPIDs, err := o.listPIDs()
	if err != nil {
		return nil, err
	}
	for _, pid := range allPIDs {
		if _, isWorker := workerSet[pid]; isWorker {
			continue
		}
		info, alive, err := o.processBirth(pid)
		if err != nil || !alive || info.UID != uid {
			continue
		}
		held, alive, err := o.processSocks(pid)
		if err != nil || !alive {
			continue
		}
		for _, sock := range held {
			if int(sock.Address.Port()) != port {
				continue
			}
			if _, owned := ownGen[sock.GenCnt]; owned {
				continue
			}
			sockets = append(sockets, AttributedListener{
				Address:  sock.Address,
				Own:      false,
				Identity: sock.GenCnt,
			})
		}
	}

	return sockets, nil
}

// DarwinSessionProcesses resolves the exact process tree rooted at leader with
// kernel process birth evidence (startSec, startUsec). If the leader PID was
// recycled to a different birth time, it returns ErrCommandGone-equivalent empty.
func DarwinSessionProcesses(leader int, startSec, startUsec uint64) ([]int, bool, error) {
	if leader <= 1 || (startSec == 0 && startUsec == 0) {
		return nil, false, ErrIncompleteObservation
	}
	return darwinSessionProcessesWith(leader, startSec, startUsec, defaultDarwinObserver())
}

func darwinSessionProcessesWith(leader int, startSec, startUsec uint64, obs darwinObserver) ([]int, bool, error) {
	uid := obs.euid()
	allPIDs, err := obs.listPIDs()
	if err != nil {
		return nil, false, err
	}
	procs := make(map[int]DarwinProcessInfo, len(allPIDs))
	for _, pid := range allPIDs {
		info, alive, err := obs.processBirth(pid)
		if err != nil || !alive || info.UID != uid {
			continue
		}
		procs[pid] = info
	}
	if leaderInfo, ok := procs[leader]; ok {
		if leaderInfo.StartSec != startSec || leaderInfo.StartUsec != startUsec {
			// Leader PID was recycled by the kernel; never attribute the new process.
			return nil, false, nil
		}
	}
	member := make(map[int]bool)
	if _, ok := procs[leader]; ok {
		member[leader] = true
	}
	for pid, info := range procs {
		if info.PGID == leader && !bornBefore(info, startSec, startUsec) {
			member[pid] = true
		}
	}
	changed := true
	for changed {
		changed = false
		for pid, info := range procs {
			if member[pid] || !member[info.PPID] {
				continue
			}
			parent := procs[info.PPID]
			if !bornBefore(info, parent.StartSec, parent.StartUsec) {
				member[pid] = true
				changed = true
			}
		}
	}
	if len(member) == 0 {
		return nil, false, nil
	}
	result := make([]int, 0, len(member))
	for pid := range member {
		result = append(result, pid)
	}
	return result, true, nil
}

func bornBefore(info DarwinProcessInfo, sec, usec uint64) bool {
	if info.StartSec != sec {
		return info.StartSec < sec
	}
	return info.StartUsec < usec
}
