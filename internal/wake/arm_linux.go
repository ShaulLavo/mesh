package wake

import (
	"bufio"
	"bytes"
	"cmp"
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

// controlCard is a variable so tests never change a real card.
var controlCard = ethtoolWOL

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
	info, err := readWOL(device)
	if err != nil {
		return state, err
	}
	state.Supported = info.Supported&unix.WAKE_MAGIC != 0
	state.Armed = wakesForMesh(info)
	state.Firmware = firmwareWakeState(device)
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

// Arm stores wake on magic packet for restarts and then turns it on. It is
// idempotent, so callers may run it on every "wake allow".
func Arm(ctx context.Context, mac string) (ArmState, error) {
	state, err := Inspect(ctx, mac)
	if err != nil {
		return state, err
	}
	if !state.Supported {
		return state, fmt.Errorf("%w: %s reports no magic packet support", ErrArmUnsupported, state.Device)
	}
	notes, err := systemLinkFiles().allow(ctx, state.Device)
	if err != nil {
		return state, err
	}
	// allow has read the card back, so the grant doesn't outrun the hardware.
	state.Armed, state.Notes = true, notes
	return state, nil
}

// Disarm reverses Arm, also for the other cards Arm reached, and has read each
// of them back when it succeeds. It is safe to run twice. Without a MAC, or
// without a card that has it, it still takes back what Arm stored for restarts.
// The state has only the device and the notes.
func Disarm(ctx context.Context, mac string) (ArmState, error) {
	var device string
	var err error
	if mac != "" {
		device, err = deviceForMAC(mac)
	}
	if err != nil && !errors.Is(err, errNoInterface) {
		return ArmState{}, err
	}
	notes, err := systemLinkFiles().deny(ctx, device)
	return ArmState{Device: device, Notes: notes}, err
}

// wakeMagicSecure is WAKE_MAGICSECURE in linux/ethtool.h: a magic packet with a
// password in it.
const wakeMagicSecure = 1 << 6

var errIgnored = errors.New("the driver ignored the request")

const magicModes = unix.WAKE_MAGIC | wakeMagicSecure

// wakesForMesh is false for a card that wants a password: Mesh sends none.
func wakesForMesh(info ethtoolWolInfo) bool { return info.Wolopts&magicModes == unix.WAKE_MAGIC }

// turnWOLOn also sets a card that is on: it may wake on more than magic packets.
// What the card says afterwards counts, not the driver's answer. A driver may
// accept a request and ignore it, or fail after the change.
func turnWOLOn(device string) error {
	refused := setWOL(device, ethtoolWolInfo{Wolopts: unix.WAKE_MAGIC})
	after, err := readWOL(device)
	switch {
	case err != nil:
		return fmt.Errorf("can't tell whether waking is on for %s: %w", device, errors.Join(refused, err))
	case wakesForMesh(after):
		return nil
	case after.Wolopts&wakeMagicSecure != 0:
		return fmt.Errorf("%s still wants a SecureOn password for waking, and Mesh sends none: %w", device, cmp.Or(refused, errIgnored))
	case refused != nil:
		return fmt.Errorf("waking is off for %s: %w", device, refused)
	}
	return fmt.Errorf("waking is off for %s: %w: the driver did not keep wake on magic packet", device, ErrArmUnsupported)
}

// turnWOLOff counts a card without wake support as off. See turnWOLOn for why
// it reads the card again.
func turnWOLOff(device string) error {
	info, err := readWOL(device)
	if errors.Is(err, ErrArmUnsupported) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("can't tell whether waking is off for %s: %w", device, err)
	}
	if info.Wolopts&magicModes == 0 {
		return nil
	}
	info.Wolopts &^= magicModes
	refused := setWOL(device, info)
	after, err := readWOL(device)
	switch {
	case err != nil:
		return fmt.Errorf("can't tell whether waking is off for %s: %w", device, errors.Join(refused, err))
	case after.Wolopts&magicModes == 0:
		return nil
	}
	return fmt.Errorf("waking is still on for %s: %w", device, cmp.Or(refused, errIgnored))
}

func readWOL(device string) (ethtoolWolInfo, error) {
	info := ethtoolWolInfo{Cmd: unix.ETHTOOL_GWOL}
	err := controlCard(device, &info)
	return info, err
}

func setWOL(device string, info ethtoolWolInfo) error {
	info.Cmd = unix.ETHTOOL_SWOL
	if err := controlCard(device, &info); err != nil {
		return fmt.Errorf("set wake on LAN: %w", err)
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
