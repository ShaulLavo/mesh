//go:build darwin

package sockdiag

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Verified against Apple XNU <libproc.h> and <sys/proc_info.h> on darwin/arm64.
const (
	procPIDListFDs      = 1
	procPIDTBSDInfo     = 3
	procPIDFDSocketInfo = 3
	proxFDTypeSocket    = 2
	sockinfoTCP         = 2
	tsiStateListen      = 1
	iniIPv4             = 0x1
	iniIPv6             = 0x2
	darwinAFInet        = 2
	darwinAFInet6       = 30

	sizeofProcBSDInfo    = 136
	offsetBSDPID         = 12
	offsetBSDPPID        = 16
	offsetBSDUID         = 20
	offsetBSDPGID        = 100
	offsetBSDStartSec    = 120
	offsetBSDStartUsec   = 128
	sizeofProcFDInfo     = 8
	sizeofSocketFDInfo   = 792
	offsetSoiFamily      = 184
	offsetSoiKind        = 256
	offsetInsiLPort      = 268
	offsetInsiGenCnt     = 272
	offsetInsiVFlag      = 288
	offsetInsiLAddr      = 312
	offsetInsiLAddrIPv4  = 324 // insi_laddr + 12-byte in4in6_addr padding
	offsetTCPSIState     = 344
	maxDarwinPIDBuffer   = 65536
	maxDarwinFDBufferLen = 1 << 20
)

// DarwinProcessInfo holds kernel-verified process metadata from PROC_PIDTBSDINFO.
type DarwinProcessInfo struct {
	PID       int
	PPID      int
	PGID      int
	UID       uint32
	StartSec  uint64
	StartUsec uint64
}

// DarwinSocket holds one listening TCP socket attributed via libproc.
type DarwinSocket struct {
	PID     int
	FD      int32
	Address netip.AddrPort
	GenCnt  uint64
}

type libprocAPI struct {
	listAllPIDs func(buffer unsafe.Pointer, buffersize int32) int32
	pidInfo     func(pid int32, flavor int32, arg uint64, buffer unsafe.Pointer, buffersize int32) int32
	pidFDInfo   func(pid int32, fd int32, flavor int32, buffer unsafe.Pointer, buffersize int32) int32
}

var (
	libprocOnce sync.Once
	libprocInst *libprocAPI
	libprocErr  error
)

func getLibproc() (*libprocAPI, error) {
	libprocOnce.Do(func() {
		libprocInst, libprocErr = loadLibproc()
	})
	return libprocInst, libprocErr
}

func loadLibproc() (*libprocAPI, error) {
	handle, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("sockdiag: open libSystem: %w", err)
	}
	api := &libprocAPI{}
	for _, binding := range []struct {
		name   string
		target any
	}{
		{"proc_listallpids", &api.listAllPIDs},
		{"proc_pidinfo", &api.pidInfo},
		{"proc_pidfdinfo", &api.pidFDInfo},
	} {
		sym, err := purego.Dlsym(handle, binding.name)
		if err != nil {
			_ = purego.Dlclose(handle)
			return nil, fmt.Errorf("sockdiag: resolve %s: %w", binding.name, err)
		}
		purego.RegisterFunc(binding.target, sym)
	}
	return api, nil
}

// DarwinProcessBirth reads kernel process metadata including creation time.
func DarwinProcessBirth(pid int) (DarwinProcessInfo, bool, error) {
	if pid <= 0 {
		return DarwinProcessInfo{}, false, errors.New("sockdiag: invalid pid")
	}
	api, err := getLibproc()
	if err != nil {
		return DarwinProcessInfo{}, false, err
	}
	var buf [sizeofProcBSDInfo]byte
	n := api.pidInfo(int32(pid), procPIDTBSDInfo, 0, unsafe.Pointer(&buf[0]), sizeofProcBSDInfo) //nolint:gosec // valid PID fits in int32
	if n == 0 {
		return DarwinProcessInfo{}, false, nil
	}
	if n != sizeofProcBSDInfo {
		return DarwinProcessInfo{}, false, fmt.Errorf("%w: proc_pidinfo(%d, PROC_PIDTBSDINFO) returned %d bytes", ErrIncompleteObservation, pid, n)
	}
	return parseProcBSDInfo(buf[:]), true, nil
}

func parseProcBSDInfo(buf []byte) DarwinProcessInfo {
	return DarwinProcessInfo{
		PID:       int(binary.LittleEndian.Uint32(buf[offsetBSDPID : offsetBSDPID+4])),
		PPID:      int(binary.LittleEndian.Uint32(buf[offsetBSDPPID : offsetBSDPPID+4])),
		UID:       binary.LittleEndian.Uint32(buf[offsetBSDUID : offsetBSDUID+4]),
		PGID:      int(binary.LittleEndian.Uint32(buf[offsetBSDPGID : offsetBSDPGID+4])),
		StartSec:  binary.LittleEndian.Uint64(buf[offsetBSDStartSec : offsetBSDStartSec+8]),
		StartUsec: binary.LittleEndian.Uint64(buf[offsetBSDStartUsec : offsetBSDStartUsec+8]),
	}
}

// DarwinListAllPIDs enumerates all process IDs visible via proc_listallpids.
func DarwinListAllPIDs() ([]int, error) {
	api, err := getLibproc()
	if err != nil {
		return nil, err
	}
	count := api.listAllPIDs(nil, 0)
	if count <= 0 {
		return nil, fmt.Errorf("%w: proc_listallpids probe failed", ErrIncompleteObservation)
	}
	capacity := min(int(count)+64, maxDarwinPIDBuffer)
	for range 4 {
		raw := make([]int32, capacity)
		bytesLen := int32(len(raw) * 4) //nolint:gosec // bounded by maxDarwinPIDBuffer
		got := api.listAllPIDs(unsafe.Pointer(&raw[0]), bytesLen)
		if got <= 0 {
			return nil, fmt.Errorf("%w: proc_listallpids read failed", ErrIncompleteObservation)
		}
		if int(got) < len(raw) {
			pids := make([]int, 0, got)
			for _, pid := range raw[:got] {
				if pid > 0 {
					pids = append(pids, int(pid))
				}
			}
			return pids, nil
		}
		if capacity >= maxDarwinPIDBuffer {
			return nil, fmt.Errorf("%w: process table exceeds bound", ErrIncompleteObservation)
		}
		capacity = min(capacity*2, maxDarwinPIDBuffer)
	}
	return nil, fmt.Errorf("%w: process table grew past retry bound", ErrIncompleteObservation)
}

// DarwinProcessTCPListeners inspects all open TCP listening sockets of pid via libproc.
func DarwinProcessTCPListeners(pid int) ([]DarwinSocket, bool, error) {
	api, err := getLibproc()
	if err != nil {
		return nil, false, err
	}
	fds, alive, err := darwinListProcessFDs(api, pid)
	if err != nil || !alive {
		return nil, alive, err
	}
	var listeners []DarwinSocket
	var sockBuf [sizeofSocketFDInfo]byte
	for _, fd := range fds {
		if fd.fdType != proxFDTypeSocket {
			continue
		}
		n := api.pidFDInfo(int32(pid), fd.fd, procPIDFDSocketInfo, unsafe.Pointer(&sockBuf[0]), sizeofSocketFDInfo) //nolint:gosec // pid fits in int32
		if n == 0 {
			// Socket may have closed concurrently; verify process still exists.
			continue
		}
		if n != sizeofSocketFDInfo {
			return nil, true, fmt.Errorf("%w: proc_pidfdinfo(%d, %d) returned %d bytes", ErrIncompleteObservation, pid, fd.fd, n)
		}
		sock, ok, err := parseDarwinTCPSocket(pid, fd.fd, sockBuf[:])
		if err != nil {
			return nil, true, err
		}
		if ok {
			listeners = append(listeners, sock)
		}
	}
	return listeners, true, nil
}

type darwinFDEntry struct {
	fd     int32
	fdType uint32
}

func darwinListProcessFDs(api *libprocAPI, pid int) ([]darwinFDEntry, bool, error) {
	needed := api.pidInfo(int32(pid), procPIDListFDs, 0, nil, 0) //nolint:gosec // pid fits in int32
	if needed <= 0 {
		// Distinguish exited process from unreadable/other-UID process.
		_, alive, err := DarwinProcessBirth(pid)
		if err != nil {
			return nil, false, err
		}
		if !alive {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("%w: cannot inspect file descriptors of process %d", ErrIncompleteObservation, pid)
	}
	size := min(int(needed)+64*sizeofProcFDInfo, maxDarwinFDBufferLen)
	for range 4 {
		buf := make([]byte, size)
		got := api.pidInfo(int32(pid), procPIDListFDs, 0, unsafe.Pointer(&buf[0]), int32(len(buf))) //nolint:gosec // bounded by maxDarwinFDBufferLen
		if got <= 0 {
			_, alive, err := DarwinProcessBirth(pid)
			if err != nil {
				return nil, false, err
			}
			if !alive {
				return nil, false, nil
			}
			return nil, true, fmt.Errorf("%w: cannot read file descriptors of process %d", ErrIncompleteObservation, pid)
		}
		if int(got) < len(buf) {
			count := int(got) / sizeofProcFDInfo
			entries := make([]darwinFDEntry, 0, count)
			for i := range count {
				off := i * sizeofProcFDInfo
				entries = append(entries, darwinFDEntry{
					fd:     int32(binary.LittleEndian.Uint32(buf[off : off+4])), //nolint:gosec // kernel fd
					fdType: binary.LittleEndian.Uint32(buf[off+4 : off+8]),
				})
			}
			return entries, true, nil
		}
		if size >= maxDarwinFDBufferLen {
			return nil, true, fmt.Errorf("%w: descriptor table for process %d exceeds bound", ErrIncompleteObservation, pid)
		}
		size = min(size*2, maxDarwinFDBufferLen)
	}
	return nil, true, fmt.Errorf("%w: descriptor table for process %d grew past retries", ErrIncompleteObservation, pid)
}

func parseDarwinTCPSocket(pid int, fd int32, buf []byte) (DarwinSocket, bool, error) {
	family := int32(binary.LittleEndian.Uint32(buf[offsetSoiFamily : offsetSoiFamily+4])) //nolint:gosec // kernel af
	kind := int32(binary.LittleEndian.Uint32(buf[offsetSoiKind : offsetSoiKind+4]))       //nolint:gosec // kernel kind
	if kind != sockinfoTCP || (family != darwinAFInet && family != darwinAFInet6) {
		return DarwinSocket{}, false, nil
	}
	tcpState := int32(binary.LittleEndian.Uint32(buf[offsetTCPSIState : offsetTCPSIState+4])) //nolint:gosec // kernel state
	if tcpState != tsiStateListen {
		return DarwinSocket{}, false, nil
	}
	port := binary.BigEndian.Uint16(buf[offsetInsiLPort : offsetInsiLPort+2])
	gencnt := binary.LittleEndian.Uint64(buf[offsetInsiGenCnt : offsetInsiGenCnt+8])
	vflag := buf[offsetInsiVFlag]
	if port == 0 || gencnt == 0 {
		return DarwinSocket{}, false, fmt.Errorf("%w: incomplete TCP socket identity for pid %d fd %d", ErrIncompleteObservation, pid, fd)
	}
	addr, ok := parseDarwinLocalAddr(family, vflag, buf)
	if !ok {
		return DarwinSocket{}, false, fmt.Errorf("%w: unrecognized address family %d (vflag=%d) for pid %d fd %d", ErrIncompleteObservation, family, vflag, pid, fd)
	}
	return DarwinSocket{
		PID:     pid,
		FD:      fd,
		Address: netip.AddrPortFrom(addr, port),
		GenCnt:  gencnt,
	}, true, nil
}

func parseDarwinLocalAddr(family int32, vflag byte, buf []byte) (netip.Addr, bool) {
	if family == darwinAFInet || (vflag&iniIPv4 != 0 && vflag&iniIPv6 == 0) {
		return netip.AddrFrom4([4]byte(buf[offsetInsiLAddrIPv4 : offsetInsiLAddrIPv4+4])), true
	}
	if family == darwinAFInet6 || vflag&iniIPv6 != 0 {
		return netip.AddrFrom16([16]byte(buf[offsetInsiLAddr : offsetInsiLAddr+16])), true
	}
	return netip.Addr{}, false
}
