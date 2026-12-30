package wake

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const networkClass = "/sys/class/net"

// The kernel's name_assign_type values that matter for a card's name.
const (
	nameEnumerated  = "1"
	namePredictable = "2"
	nameFromUser    = "3"
	nameChanged     = "4"
)

// systemdVersion returns 0 when the machine has no udevadm.
func systemdVersion(ctx context.Context) (int, error) {
	contents, err := runCommand(ctx, "udevadm", "--version")
	if errors.Is(err, exec.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read systemd version: %w", err)
	}
	fields := strings.Fields(string(contents))
	if len(fields) == 0 {
		return 0, errors.New("udevadm reported no version")
	}
	version, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, fmt.Errorf("read systemd version: %w", err)
	}
	return version, nil
}

// recordedLinkFile is the file that applied when the card last appeared.
func recordedLinkFile(ctx context.Context, device string) (string, error) {
	contents, err := runCommand(ctx, "udevadm", "info", "--query=property", "--path="+filepath.Join(networkClass, device))
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect udev link file for %s: %w", device, err)
	}
	return outputValue(contents, "ID_NET_LINK_FILE"), nil
}

// bootScript runs in a mount namespace of its own, so nothing it covers changes
// for the machine: $1 is a file to leave out, $2 replaces the card's
// name_assign_type and $3 is the card.
const bootScript = `set -e
[ -z "$1" ] || mount --bind /dev/null "$1"
[ -z "$2" ] || mount --bind "$2" "/sys/class/net/$3/name_assign_type"
exec udevadm test-builtin --action=add net_setup_link "/sys/class/net/$3"`

// linkAtBoot asks systemd what it does with the card when it appears. A running
// card normally answers with the name it has, because the usual policy keeps a
// name that was already given. systemd therefore gets to see the card as the
// kernel names it at boot. This needs systemd 256; older ones would apply the
// settings.
func linkAtBoot(ctx context.Context, device, hidden string) (bootLink, error) {
	contents, err := os.ReadFile(filepath.Join(networkClass, device, "name_assign_type")) //nolint:gosec // sysfs attribute of a card the kernel listed
	if err != nil {
		return bootLink{}, fmt.Errorf("inspect the name of %s: %w", device, err)
	}
	assigned := strings.TrimSpace(string(contents))
	atBoot := ""
	if assigned == nameFromUser || assigned == nameChanged {
		if atBoot, err = temporaryFile(nameEnumerated + "\n"); err != nil {
			return bootLink{}, err
		}
		defer func() { _ = os.Remove(atBoot) }()
	}
	output, err := runConfiguredCommand(ctx, func(command *exec.Cmd) {
		command.SysProcAttr = &syscall.SysProcAttr{Unshareflags: unix.CLONE_NEWNS}
		command.Env = append(os.Environ(), "SYSTEMD_LOG_LEVEL=debug", "SYSTEMD_LOG_TARGET=console", "SYSTEMD_LOG_COLOR=0", "SYSTEMD_LOG_LOCATION=0")
	}, "sh", "-c", bootScript, "sh", hidden, atBoot, device)
	if err != nil {
		return bootLink{}, fmt.Errorf("ask systemd about %s: %w", device, err)
	}
	kernelNamed := assigned == nameEnumerated || assigned == namePredictable
	return parseBootLink(output, device, kernelNamed), nil
}

func temporaryFile(contents string) (string, error) {
	file, err := os.CreateTemp("", "mesh-wake-*")
	if err != nil {
		return "", fmt.Errorf("prepare the question to systemd: %w", err)
	}
	_, err = file.WriteString(contents)
	if err = errors.Join(err, file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return "", fmt.Errorf("prepare the question to systemd: %w", err)
	}
	return file.Name(), nil
}

var (
	policyName  = regexp.MustCompile(`: Policy \*[a-z]+\* yields "([^"]+)"\.$`)
	settingName = regexp.MustCompile(`, using specified Name=(\S+)\.$`)
	unchanged   = regexp.MustCompile(`: (Policies didn't yield a name and Name= is not given, not renaming\.|Policy \*kernel\*: keeping predictable kernel name)$`)
)

// parseBootLink reads systemd's answer. The name counts only when systemd says
// where it comes from: the ID_NET_NAME it also prints is the current name
// whenever nothing else names the card.
func parseBootLink(output []byte, device string, kernelNamed bool) bootLink {
	link := bootLink{asked: true, file: outputValue(output, "ID_NET_LINK_FILE")}
	if dropIns := outputValue(output, "ID_NET_LINK_FILE_DROPINS"); dropIns != "" {
		link.dropIns = strings.Split(dropIns, ":")
	}
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		line := scanner.Text()
		if match := policyName.FindStringSubmatch(line); match != nil {
			link.name = match[1]
		}
		if match := settingName.FindStringSubmatch(line); match != nil {
			link.name = match[1]
		}
		if kernelNamed && unchanged.MatchString(line) {
			link.name = device
		}
	}
	return link
}

func outputValue(output []byte, key string) string {
	for line := range bytes.Lines(output) {
		if value, found := strings.CutPrefix(strings.TrimSpace(string(line)), key+"="); found {
			return value
		}
	}
	return ""
}

func wakeableCards() ([]string, error) {
	entries, err := os.ReadDir(networkClass)
	if err != nil {
		return nil, fmt.Errorf("list network cards: %w", err)
	}
	var cards []string
	for _, entry := range entries {
		if wakeable(entry.Name()) {
			cards = append(cards, entry.Name())
		}
	}
	slices.Sort(cards)
	return cards, nil
}

// wakeable leaves out virtual interfaces, Wi-Fi and cards whose driver doesn't
// know wake on magic packet.
func wakeable(device string) bool {
	if _, err := os.Stat(filepath.Join(networkClass, device, "device")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(networkClass, device, "wireless")); err == nil {
		return false
	}
	info := ethtoolWolInfo{Cmd: unix.ETHTOOL_GWOL}
	return ethtoolWOL(device, &info) == nil && info.Supported&unix.WAKE_MAGIC != 0
}

// reloadUdevRules makes the new setting apply to a card that is plugged in
// again before the next restart.
func reloadUdevRules(ctx context.Context) error {
	if _, err := runCommand(ctx, "udevadm", "control", "--reload"); err != nil {
		return fmt.Errorf("reload udev rules: %w", err)
	}
	return nil
}
