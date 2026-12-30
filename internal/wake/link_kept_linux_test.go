package wake_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/wake"
)

const (
	cardMAC    = "02:00:5e:10:00:01"
	namePolicy = "NamePolicy=keep kernel database onboard slot path\n"
)

// machine has a stand-in for its card, for udev and for systemd's directory.
type machine struct {
	card     *wake.FakeCard
	linkFile string
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{card: wake.UseCard(t, cardMAC), linkFile: wake.UseLinkDir(t, t.TempDir())}
	stock := filepath.Join(t.TempDir(), "99-default.link")
	write(t, stock, "[Match]\nOriginalName=*\n\n[Link]\n"+namePolicy, 0o600)
	udevNames(t, stock)
	return m
}

// arm runs the hidden command that "mesh wake allow" runs under sudo.
func (m *machine) arm(t *testing.T) error {
	t.Helper()
	for _, name := range []string{"HOME", "MESH_CONFIG_DIR", "MESH_STATE_DIR"} {
		t.Setenv(name, t.TempDir())
	}
	command := cli.NewCommand(cli.Dependencies{})
	command.SetArgs([]string{"wake", "arm", "--mac", cardMAC, "--json"})
	if err := command.ExecuteContext(t.Context()); err != nil {
		return fmt.Errorf("mesh wake arm: %w", err)
	}
	return nil
}

// requireStored expects a file that keeps the card's name and wakes it, and a
// card that wakes on magic packets only.
func (m *machine) requireStored(t *testing.T) {
	t.Helper()
	if got := read(t, m.linkFile); !strings.Contains(got, "\nMACAddress="+cardMAC+"\n\n[Link]\n"+namePolicy+"WakeOnLan=magic\n") {
		t.Errorf("file = %q, want the naming policy and waking on", got)
	}
	if m.card.Modes != wake.WakeOnMagic {
		t.Errorf("card modes = %#x, want magic packets only", m.card.Modes)
	}
}

// After a restart, udev names Mesh's own file as the active one. Writing it anew
// would then drop NamePolicy, and the card gets another name at the next restart.
func TestASecondAllowKeepsMeshsLinkFile(t *testing.T) {
	m := newMachine(t)
	m.card.Modes = wake.WakeOnMagic | wake.WakeOnPhy
	if err := m.arm(t); err != nil {
		t.Fatal(err)
	}
	m.requireStored(t)
	first := read(t, m.linkFile)

	udevNames(t, m.linkFile)
	m.card.Modes = 0
	if err := m.arm(t); err != nil {
		t.Fatal(err)
	}
	m.requireStored(t)
	if got := read(t, m.linkFile); got != first {
		t.Fatalf("file = %q, want it unchanged: %q", got, first)
	}
}

// Without the settings of the active file, Mesh's file would have no NamePolicy.
func TestARefusedAllowChangesNothing(t *testing.T) {
	for name, active := range map[string]string{
		"gone":             "",
		"for another card": "[Match]\nMACAddress=02:00:5e:10:00:02\n\n[Link]\n" + namePolicy + "WakeOnLan=magic\n",
	} {
		for state, modes := range map[string]uint32{"card on": wake.WakeOnMagic, "card off": 0} {
			t.Run(name+", "+state, func(t *testing.T) { testARefusedAllowChangesNothing(t, active, modes) })
		}
	}
}

func testARefusedAllowChangesNothing(t *testing.T, active string, modes uint32) {
	t.Helper()
	m := newMachine(t)
	m.card.Modes = modes
	if active != "" {
		write(t, m.linkFile, active, 0o600)
	}
	udevNames(t, m.linkFile)
	err := m.arm(t)
	if err == nil || !strings.Contains(err.Error(), "restart this machine first, then run mesh wake allow again") {
		t.Errorf("error = %v, want the advice to restart", err)
	}
	if got := read(t, m.linkFile); got != active {
		t.Errorf("file = %q, want it unchanged: %q", got, active)
	}
	if m.card.Modes != modes {
		t.Errorf("card modes = %#x, want them unchanged: %#x", m.card.Modes, modes)
	}
}

// A restart wouldn't change this file, so refusing it would never end.
func TestAllowKeepsTheNameWhenWakingWasTurnedOffByHand(t *testing.T) {
	m := newMachine(t)
	write(t, m.linkFile, "[Match]\nMACAddress="+cardMAC+"\n\n[Link]\n"+namePolicy+"WakeOnLan=off\n", 0o600)
	udevNames(t, m.linkFile)
	if err := m.arm(t); err != nil {
		t.Fatal(err)
	}
	m.requireStored(t)
}

func TestADriverThatRefusesLeavesNoFile(t *testing.T) {
	m := newMachine(t)
	m.card.Refuses = true
	if err := m.arm(t); err == nil || !strings.Contains(err.Error(), "the driver refused") {
		t.Fatalf("error = %v, want the driver's", err)
	}
	if got := read(t, m.linkFile); got != "" {
		t.Fatalf("file = %q, want none", got)
	}
}

// With 99-default.link masked, no file applies, and the card has the kernel's name.
func TestAllowWorksWithoutAnActiveLinkFile(t *testing.T) {
	m := newMachine(t)
	udevNames(t, "")
	if err := m.arm(t); err != nil {
		t.Fatal(err)
	}
	if got := read(t, m.linkFile); !strings.HasSuffix(got, "\n[Link]\nWakeOnLan=magic\n") || m.card.Modes != wake.WakeOnMagic {
		t.Fatalf("file = %q, card modes = %#x; want only waking on", got, m.card.Modes)
	}
}

// udevNames puts a stand-in for udevadm first on PATH.
func udevNames(t *testing.T, linkFile string) {
	t.Helper()
	dir := t.TempDir()
	answer := ""
	if linkFile != "" {
		answer = "echo 'ID_NET_LINK_FILE=" + linkFile + "'\n"
	}
	write(t, filepath.Join(dir, "udevadm"), "#!/bin/sh\n"+answer, 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func write(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

// read returns nothing for a file that is gone.
func read(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path) //nolint:gosec // the test's own temporary directory
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(contents)
}
