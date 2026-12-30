package wake

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

const sopassMax = 6

type ethtoolWolInfo struct {
	Cmd       uint32
	Supported uint32
	Wolopts   uint32
	Sopass    [sopassMax]byte
}

type ethtoolIfreq struct {
	Name [unix.IFNAMSIZ]byte
	Data *ethtoolWolInfo
}

// Inspect reports what the NIC behind mac will do on a magic packet. It needs
// root: the kernel gates ETHTOOL_GWOL behind CAP_NET_ADMIN.
func Inspect(ctx context.Context, mac string) (ArmState, error) {
	device, err := deviceForMAC(mac)
	if err != nil {
		return ArmState{}, err
	}
	state := ArmState{Device: device}
	info := ethtoolWolInfo{Cmd: unix.ETHTOOL_GWOL}
	if err := ethtoolWOL(device, &info); err != nil {
		return ArmState{Device: device}, err
	}
	state.Supported = info.Supported&unix.WAKE_MAGIC != 0
	state.Armed = info.Wolopts&unix.WAKE_MAGIC != 0
	state.Firmware = firmwareWakeState(device)
	state.Persisted, err = systemLinkFiles().persists(ctx, mac, device)
	if err != nil {
		return state, err
	}
	return state, nil
}

// firmwareWakeState reads the ACPI wake source for the NIC's PCI function.
// A board that lists the NIC as disabled never delivers the packet to the
// driver, and no amount of ethtool state changes that.
func firmwareWakeState(device string) string {
	link, err := os.Readlink(filepath.Join("/sys/class/net", device, "device"))
	if err != nil {
		return ""
	}
	contents, err := os.ReadFile("/proc/acpi/wakeup")
	if err != nil {
		return ""
	}
	return parseACPIWakeup(contents, "pci:"+filepath.Base(link))
}

func parseACPIWakeup(contents []byte, slot string) string {
	scanner := bufio.NewScanner(bytes.NewReader(contents))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || fields[len(fields)-1] != slot {
			continue
		}
		// The status column carries a leading "*" when the source is armed.
		if strings.Contains(fields[2], "disabled") {
			return "disabled"
		}
		return "enabled"
	}
	return ""
}

// Arm turns on wake for magic packets and makes it survive a reboot. It is
// idempotent, so callers may run it on every "wake allow".
func Arm(ctx context.Context, mac string) (ArmState, error) {
	state, err := Inspect(ctx, mac)
	if err != nil {
		return state, err
	}
	if !state.Supported {
		return state, fmt.Errorf("%w: %s reports no magic packet support", ErrArmUnsupported, state.Device)
	}
	if !state.Armed {
		if err := setWOL(state.Device, unix.WAKE_MAGIC); err != nil {
			return state, err
		}
	}
	notes, err := systemLinkFiles().persist(ctx, state.Device)
	if err != nil {
		return state, err
	}
	// Re-read rather than trusting the write: a driver may accept ETHTOOL_SWOL
	// and silently keep wake off, and a grant must not outrun the hardware.
	verified, err := Inspect(ctx, mac)
	verified.Notes = notes
	if err != nil {
		return verified, err
	}
	if !verified.Ready() {
		return verified, fmt.Errorf("%w: %s did not keep wake on magic packet", ErrArmUnsupported, verified.Device)
	}
	return verified, nil
}

// Disarm reverses Arm, also for the other cards Arm reached. It is safe to run
// twice.
func Disarm(ctx context.Context, mac string) (ArmState, error) {
	// The NIC may be gone entirely. What lasts across restarts still has to go.
	device, missing := deviceForMAC(mac)
	others, notes, err := systemLinkFiles().forget(ctx, device)
	if err != nil {
		return ArmState{Device: device, Notes: notes}, err
	}
	for _, other := range others {
		if err := clearWOL(other); err != nil {
			return ArmState{Device: device, Notes: notes}, err
		}
	}
	if len(others) != 0 {
		notes = append(notes, fmt.Sprintf("Waking is off for %s too.", strings.Join(others, ", ")))
	}
	if missing != nil {
		return ArmState{Notes: notes}, nil //nolint:nilerr // an absent NIC has nothing left to turn off
	}
	if err := clearWOL(device); err != nil {
		return ArmState{Device: device, Notes: notes}, err
	}
	state, err := Inspect(ctx, mac)
	state.Notes = notes
	return state, err
}

func clearWOL(device string) error {
	info := ethtoolWolInfo{Cmd: unix.ETHTOOL_GWOL}
	if err := ethtoolWOL(device, &info); err != nil {
		return err
	}
	if info.Wolopts&unix.WAKE_MAGIC == 0 {
		return nil
	}
	return setWOL(device, info.Wolopts&^unix.WAKE_MAGIC)
}

func setWOL(device string, options uint32) error {
	info := ethtoolWolInfo{Cmd: unix.ETHTOOL_SWOL, Wolopts: options}
	if err := ethtoolWOL(device, &info); err != nil {
		return fmt.Errorf("set wake on LAN for %s: %w", device, err)
	}
	return nil
}

func ethtoolWOL(device string, info *ethtoolWolInfo) error {
	if device == "" || len(device) >= unix.IFNAMSIZ {
		return fmt.Errorf("invalid interface name %q", device)
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open ethtool socket: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	var request ethtoolIfreq
	copy(request.Name[:], device)
	request.Data = info
	// SIOCETHTOOL takes an ifreq whose union member is a pointer to the command
	// struct. x/sys keeps its ifreqData type unexported, so the layout is built
	// here; request holds a typed *ethtoolWolInfo so the pointee stays reachable.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.SIOCETHTOOL), uintptr(unsafe.Pointer(&request))) //nolint:gosec // G103: the ifreq layout is fixed by the kernel ABI and the pointee is kept alive below
	runtime.KeepAlive(info)
	if errno == 0 {
		return nil
	}
	switch {
	case errors.Is(errno, unix.EPERM), errors.Is(errno, unix.EACCES):
		return ErrArmPrivilege
	case errors.Is(errno, unix.EOPNOTSUPP), errors.Is(errno, unix.ENOTSUP):
		return fmt.Errorf("%w: %s has no ethtool wake support", ErrArmUnsupported, device)
	default:
		return fmt.Errorf("ethtool ioctl on %s: %w", device, errno)
	}
}

func writeRootFile(path string, contents []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".mesh-wake-*")
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	defer func() { _ = file.Close() }()
	if _, err := file.Write(contents); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := file.Chmod(0o644); err != nil {
		return fmt.Errorf("set permissions on %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("publish %s: %w", path, err)
	}
	return nil
}
