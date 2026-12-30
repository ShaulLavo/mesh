//go:build darwin

package sockdiag

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type darwinObserver struct {
	euid         func() uint32
	listPIDs     func() ([]int, error)
	processBirth func(int) (DarwinProcessInfo, bool, error)
	processSocks func(int) ([]DarwinSocket, bool, error)
	systemListen func(context.Context, int) ([]netip.Addr, error)
}

func defaultDarwinObserver() darwinObserver {
	return darwinObserver{
		euid:         func() uint32 { return uint32(os.Geteuid()) }, //nolint:gosec // effective UID is non-negative
		listPIDs:     DarwinListAllPIDs,
		processBirth: DarwinProcessBirth,
		processSocks: DarwinProcessTCPListeners,
		systemListen: darwinSystemTCPListeners,
	}
}

func attributedListeners(ctx context.Context, port int, processes func() ([]int, error)) ([]AttributedListener, error) {
	return defaultDarwinObserver().attribute(ctx, port, processes)
}

func (o darwinObserver) attribute(ctx context.Context, port int, processes func() ([]int, error)) ([]AttributedListener, error) {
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
	ownTargetAddrs := make(map[netip.Addr]struct{})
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
			if int(sock.Address.Port()) == port {
				ownTargetAddrs[sock.Address.Addr().Unmap()] = struct{}{}
			}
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

	// Cross-check system-wide listeners on the target port to catch sockets held by
	// other UIDs (such as root) whose file descriptors are not readable via libproc.
	if o.systemListen != nil {
		addrs, err := o.systemListen(ctx, port)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrIncompleteObservation, err)
		}
		for _, addr := range addrs {
			clean := addr.Unmap()
			if _, owned := ownTargetAddrs[clean]; owned {
				continue
			}
			sockets = append(sockets, AttributedListener{
				Address: netip.AddrPortFrom(clean, uint16(port)), //nolint:gosec // validated 1..65535
				Own:     false,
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

func darwinSystemTCPListeners(ctx context.Context, port int) ([]netip.Addr, error) {
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Without -l, netstat cuts IPv6 addresses to 16 characters.
	out, err := exec.CommandContext(bounded, "/usr/sbin/netstat", "-an", "-l", "-p", "tcp").Output()
	if err != nil {
		return nil, errors.New("cannot inspect system TCP listeners with netstat")
	}
	return parseNetstatDarwinListeners(out, port)
}

// Only a listener on port has to have a readable address.
func parseNetstatDarwinListeners(data []byte, port int) ([]netip.Addr, error) {
	var addresses []netip.Addr
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[5] != "LISTEN" || !strings.HasPrefix(fields[0], "tcp") {
			continue
		}
		host, listenedPort, ok := splitNetstatEndpoint(fields[3])
		if !ok {
			return nil, fmt.Errorf("cannot parse macOS listener %q", fields[3])
		}
		if listenedPort != port {
			continue
		}
		addr, err := parseNetstatHost(host, strings.Contains(fields[0], "6"))
		if err != nil {
			return nil, fmt.Errorf("cannot parse macOS listener %q: %w", fields[3], err)
		}
		addresses = append(addresses, addr)
	}
	return addresses, nil
}

func splitNetstatEndpoint(endpoint string) (string, int, bool) {
	sep := strings.LastIndexByte(endpoint, '.')
	if sep <= 0 {
		return "", 0, false
	}
	port, err := strconv.Atoi(endpoint[sep+1:])
	if err != nil || port < 1 || port > 65535 {
		return "", 0, false
	}
	return endpoint[:sep], port, true
}

func parseNetstatHost(host string, ipv6 bool) (netip.Addr, error) {
	if host == "*" && ipv6 {
		return netip.IPv6Unspecified(), nil
	}
	if host == "*" {
		return netip.IPv4Unspecified(), nil
	}
	host, _, _ = strings.Cut(host, "%")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("read listener address: %w", err)
	}
	return addr.Unmap(), nil
}
