package wake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const networkClass = "/sys/class/net"

// udevLimit bounds one question to udev. It takes milliseconds, but seconds on
// a machine whose disk is busy. The command that asks has its own limit for all
// of them.
const udevLimit = 10 * time.Second

func udevadm(ctx context.Context, args ...string) ([]byte, error) {
	return runCommandWithin(ctx, udevLimit, "udevadm", args...)
}

// systemdVersion returns 0 when the machine has no udevadm.
func systemdVersion(ctx context.Context) (int, error) {
	contents, err := udevadm(ctx, "--version")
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
	contents, err := udevadm(ctx, "info", "--query=property", "--path="+filepath.Join(networkClass, device))
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect udev link file for %s: %w", device, err)
	}
	return outputValue(contents, "ID_NET_LINK_FILE"), nil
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
	_, err := udevadm(ctx, "control", "--reload")
	if errors.Is(err, exec.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reload udev rules: %w", err)
	}
	return nil
}
