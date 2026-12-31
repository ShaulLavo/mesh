package wake_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaul/mesh/internal/cli"
	"github.com/shaul/mesh/internal/wake"
)

const (
	cardMAC   = "02:00:5e:10:00:01"
	stockFile = "[Match]\nOriginalName=*\n\n[Link]\nNamePolicy=keep kernel database onboard slot path\n"
	oldFile   = "[Match]\nMACAddress=" + cardMAC + "\n\n[Link]\nNamePolicy=keep kernel database onboard slot path\nWakeOnLan=magic\n"
)

// machine has a stand-in for its card, for udev and for systemd's directories.
type machine struct {
	card  *wake.FakeCard
	stock string
	// etc is where Mesh writes, dropIn its file for the stock .link file.
	etc, dropIn string
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	root := t.TempDir()
	m := &machine{card: wake.UseCard(t, cardMAC), etc: wake.UseSystemRoot(t, root)}
	m.stock = filepath.Join(root, "usr/lib/systemd/network/99-default.link")
	m.dropIn = filepath.Join(m.etc, "99-default.link.d", wake.DropInFile)
	write(t, m.stock, stockFile)
	class := filepath.Join(root, "sys/class/net")
	write(t, filepath.Join(class, wake.FakeCardName, "address"), cardMAC+"\n")
	write(t, filepath.Join(class, wake.FakeCardName, "device/vendor"), "")
	write(t, filepath.Join(class, "bonding_masters"), "")
	udevNames(t, m.stock)
	return m
}

// run is the hidden command that "mesh wake allow" and "deny" run under sudo.
func (m *machine) run(t *testing.T, verb, mac string) (string, error) {
	t.Helper()
	for _, name := range []string{"HOME", "MESH_CONFIG_DIR", "MESH_STATE_DIR"} {
		t.Setenv(name, t.TempDir())
	}
	command := cli.NewCommand(cli.Dependencies{})
	var stdout, stderr strings.Builder
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"wake", verb, "--mac", mac})
	if err := command.ExecuteContext(t.Context()); err != nil {
		return stderr.String(), fmt.Errorf("mesh wake %s: %w", verb, err)
	}
	return stderr.String(), nil
}

func (m *machine) mustRun(t *testing.T, verb, mac string) string {
	t.Helper()
	notes, err := m.run(t, verb, mac)
	if err != nil {
		t.Fatal(err)
	}
	return notes
}

func (m *machine) require(t *testing.T, modes uint32, dropIn string) {
	t.Helper()
	if m.card.Modes != modes {
		t.Errorf("card modes = %#x, want %#x", m.card.Modes, modes)
	}
	if got := read(t, m.dropIn); got != dropIn {
		t.Errorf("drop-in = %q, want %q", got, dropIn)
	}
	if got := read(t, m.stock); got != stockFile {
		t.Errorf("stock file = %q, want it unchanged", got)
	}
}

func TestAllowAndDenyLeaveTheFileThatNamesTheCard(t *testing.T) {
	m := newMachine(t)
	// A card that is on may wake on more than magic packets.
	for _, modes := range []uint32{wake.WakeOnMagic | wake.WakeOnPhy, 0} {
		m.card.Modes = modes
		if notes := m.mustRun(t, "arm", cardMAC); notes != "" {
			t.Errorf("notes = %q, want none", notes)
		}
		m.require(t, wake.WakeOnMagic, wake.WakeOnSetting)
	}
	m.card.Modes |= wake.WakeOnPhy
	for range 2 {
		if notes := m.mustRun(t, "disarm", cardMAC); notes != "" {
			t.Errorf("notes = %q, want none", notes)
		}
		m.require(t, wake.WakeOnPhy, "")
	}
}

func TestTheFileOfAnEarlierVersionStays(t *testing.T) {
	m := newMachine(t)
	old := filepath.Join(m.etc, wake.OldLinkFile)
	write(t, old, oldFile)
	udevNames(t, old)
	notes := m.mustRun(t, "arm", cardMAC)
	requireText(t, notes, "is from an earlier version of Mesh", old)
	_, err := m.run(t, "disarm", cardMAC)
	requireText(t, fmt.Sprint(err), "waking is off now for mesh-test0, but Mesh can't tell", old)
	if got := read(t, old); got != oldFile {
		t.Errorf("file = %q, want it unchanged", got)
	}
	if got := read(t, filepath.Join(old+".d", wake.DropInFile)); got != wake.WakeOffSetting {
		t.Errorf("drop-in = %q, want waking off", got)
	}
}

// What the card says after a request counts, not what the driver answered.
func TestTheCardIsReadBack(t *testing.T) {
	for _, test := range []struct {
		name           string
		refuses, keeps bool
		arm, disarm    string
	}{
		{"refused", true, true, "waking is off for mesh-test0: set wake on LAN: the driver refused", "waking is still on for mesh-test0: set wake on LAN: the driver refused"},
		{"ignored", false, true, "waking is off for mesh-test0: " + wake.ErrArmUnsupported.Error(), "waking is still on for mesh-test0: the driver ignored the request"},
		{"done with an error", true, false, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newMachine(t)
			m.card.Refuses, m.card.Keeps = test.refuses, test.keeps
			_, err := m.run(t, "arm", cardMAC)
			requireOutcome(t, err, test.arm)
			if test.arm != "" {
				requireText(t, fmt.Sprint(err), m.dropIn+" asks for waking on after a restart; run mesh wake deny")
			}
			m.card.Modes = wake.WakeOnMagic
			_, err = m.run(t, "disarm", cardMAC)
			requireOutcome(t, err, test.disarm)
			if test.disarm != "" {
				m.require(t, wake.WakeOnMagic, wake.WakeOffSetting)
				return
			}
			m.require(t, 0, "")
		})
	}
}

// Mesh sends no SecureOn password, so a card that wants one doesn't wake for it.
func TestACardThatWantsAPasswordIsNotReady(t *testing.T) {
	const secured = wake.WakeOnMagic | wake.WakeOnSecureOn
	for _, refuses := range []bool{true, false} {
		m := newMachine(t)
		m.card.Modes, m.card.Refuses, m.card.Keeps = secured, refuses, true
		_, err := m.run(t, "arm", cardMAC)
		requireText(t, fmt.Sprint(err), "mesh-test0 still wants a SecureOn password for waking, and Mesh sends none", m.dropIn+" asks for waking on")
		if errors.Is(err, wake.ErrArmUnsupported) {
			t.Errorf("error = %v, but the card can wake", err)
		}
		_, err = m.run(t, "disarm", cardMAC)
		requireText(t, fmt.Sprint(err), "waking is still on for mesh-test0")
		m.require(t, secured, wake.WakeOffSetting)

		m.card.Refuses, m.card.Keeps = false, false
		m.mustRun(t, "arm", cardMAC)
		m.require(t, wake.WakeOnMagic, wake.WakeOnSetting)
		m.card.Modes = secured | wake.WakeOnPhy
		m.mustRun(t, "disarm", cardMAC)
		m.require(t, wake.WakeOnPhy, "")
	}
}

// A card that has just appeared has no complete record yet. Taking that for "no
// file" would skip the card and delete the only trace of it.
func TestAnUnfinishedUdevRecordChangesNothing(t *testing.T) {
	for _, unfinished := range []string{"INTERFACE=mesh-test0", "USEC_INITIALIZED=1\nID_PROCESSING=1"} {
		m := newMachine(t)
		m.mustRun(t, "arm", cardMAC)
		udevSays(t, unfinished)
		for _, mac := range []string{cardMAC, ""} {
			_, err := m.run(t, "disarm", mac)
			requireText(t, fmt.Sprint(err), "udev is still setting up mesh-test0")
			m.require(t, wake.WakeOnMagic, wake.WakeOnSetting)
		}
		udevNames(t, m.stock)
		m.mustRun(t, "disarm", "")
		m.require(t, 0, "")

		udevSays(t, unfinished)
		_, err := m.run(t, "arm", cardMAC)
		requireText(t, fmt.Sprint(err), "udev is still setting up mesh-test0")
		m.require(t, 0, "")
	}
}

func TestACardWithoutALinkFileIsTurnedOnUntilTheRestart(t *testing.T) {
	m := newMachine(t)
	udevSays(t, "USEC_INITIALIZED=1")
	requireText(t, m.mustRun(t, "arm", cardMAC), "ends with the next restart, because no systemd .link file applies to it")
	m.require(t, wake.WakeOnMagic, "")
	m.mustRun(t, "disarm", cardMAC)
	m.require(t, 0, "")
}

func requireOutcome(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err != nil {
		t.Fatal(err)
	}
	if want != "" {
		requireText(t, fmt.Sprint(err), want)
	}
}

func TestACardWithoutWakeSupportCountsAsOff(t *testing.T) {
	m := newMachine(t)
	m.card.Unsupported = true
	m.mustRun(t, "disarm", cardMAC)
	if _, err := m.run(t, "arm", cardMAC); !errors.Is(err, wake.ErrArmUnsupported) {
		t.Fatalf("arm = %v, want it unsupported", err)
	}
	m.require(t, 0, "")
}

func TestOnlyAMissingCardIsMissing(t *testing.T) {
	m := newMachine(t)
	m.mustRun(t, "arm", cardMAC)
	failure := errors.New("no list of interfaces")
	t.Run("list fails", func(t *testing.T) {
		wake.FailInterfaces(t, failure)
		if _, err := m.run(t, "disarm", cardMAC); !errors.Is(err, failure) {
			t.Fatalf("disarm = %v, want the failed list", err)
		}
		m.require(t, wake.WakeOnMagic, wake.WakeOnSetting)
	})
	// Another card has the MAC now, or none. udev still knows which card the
	// drop-in is for.
	m.mustRun(t, "disarm", "02:00:5e:10:00:09")
	m.require(t, 0, "")
}

func TestWithoutUdevadmNothingStoredIsTouched(t *testing.T) {
	m := newMachine(t)
	path := os.Getenv("PATH")
	m.mustRun(t, "arm", cardMAC)
	t.Setenv("PATH", t.TempDir())
	for _, mac := range []string{cardMAC, ""} {
		if _, err := m.run(t, "disarm", mac); err == nil {
			t.Fatal("disarm succeeded without udev")
		}
		m.require(t, wake.WakeOnMagic, wake.WakeOnSetting)
	}
	t.Setenv("PATH", path)
	m.mustRun(t, "disarm", "")
	m.require(t, 0, "")
}

func udevNames(t *testing.T, linkFile string) {
	t.Helper()
	udevSays(t, "USEC_INITIALIZED=1\nID_NET_LINK_FILE="+linkFile)
}

func udevSays(t *testing.T, record string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\ncase $1 in --version) echo '262 (262.1)' ;; info) echo '" + record + "' ;; esac\n"
	path := filepath.Join(dir, "udevadm")
	write(t, path, script)
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // the stand-in has to run
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func requireText(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("text = %q, want it to contain %q", text, part)
		}
	}
}

func write(t *testing.T, path, contents string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(contents), 0o600)); err != nil {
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
