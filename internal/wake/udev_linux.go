package wake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const networkClass = "/sys/class/net"

// systemRoot is a variable so tests need neither root nor a real /etc.
var systemRoot = ""

// udevLimit bounds one question to udev. It takes milliseconds, but seconds on
// a machine whose disk is busy. The command that asks has its own limit for all
// of them.
const udevLimit = 10 * time.Second

func udevadm(ctx context.Context, args ...string) ([]byte, error) {
	return runCommandWithin(ctx, udevLimit, "udevadm", args...)
}

func systemdVersion(ctx context.Context) (int, error) {
	contents, err := udevadm(ctx, "--version")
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

// recordedLinkFile is the file that applied when the card last appeared. A
// machine without udevadm is exec.ErrNotFound. While udev still works on a card,
// a missing file means nothing, so that is an error too.
func recordedLinkFile(ctx context.Context, device string) (string, error) {
	contents, err := udevadm(ctx, "info", "--query=property", "--path="+filepath.Join(networkClass, device))
	if err != nil {
		return "", fmt.Errorf("inspect udev link file for %s: %w", device, err)
	}
	if outputValue(contents, "USEC_INITIALIZED") == "" || outputValue(contents, "ID_PROCESSING") != "" {
		return "", fmt.Errorf("udev is still setting up %s. Run the command again in a moment", device)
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

type wiredCard struct{ name, mac string }

// wiredCards lists the cards with hardware behind them, without Wi-Fi. It asks
// no driver, so one that fails can't stop a command for another card.
func wiredCards() ([]wiredCard, error) {
	class := systemRoot + networkClass
	entries, err := os.ReadDir(class)
	if err != nil {
		return nil, fmt.Errorf("list network cards: %w", err)
	}
	var cards []wiredCard
	for _, entry := range entries {
		dir := filepath.Join(class, entry.Name())
		hardware, err := exists(filepath.Join(dir, "device"))
		if err != nil {
			return nil, err
		}
		wireless, err := exists(filepath.Join(dir, "wireless"))
		if err != nil {
			return nil, err
		}
		if !hardware || wireless {
			continue
		}
		mac, err := os.ReadFile(filepath.Join(dir, "address")) //nolint:gosec // the kernel's own list of cards
		if err != nil {
			return nil, fmt.Errorf("read the address of %s: %w", entry.Name(), err)
		}
		cards = append(cards, wiredCard{name: entry.Name(), mac: strings.TrimSpace(string(mac))})
	}
	return cards, nil
}

// reloadUdevRules makes the new setting apply to a card that is plugged in
// again before the next restart.
func reloadUdevRules(ctx context.Context) error {
	_, err := udevadm(ctx, "control", "--reload")
	if err != nil {
		return fmt.Errorf("reload udev rules: %w", err)
	}
	return nil
}
