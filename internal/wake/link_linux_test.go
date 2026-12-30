package wake

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testCard = "lan0"

const stockLinkFile = `[Match]
OriginalName=*

[Link]
NamePolicy=keep kernel database onboard slot path
AlternativeNamesPolicy=database onboard slot path
MACAddressPolicy=persistent
`

// emptiedLinkFile is what earlier versions wrote the second time. The card has
// the kernel's name because of it.
const emptiedLinkFile = "# Managed by Mesh.\n\n[Match]\nMACAddress=c8:7f:54:56:f7:47\n\n[Link]\nWakeOnLan=magic\n"

const (
	stockName   = "99-default.link"
	stockDropIn = stockName + ".d/" + dropInFile
	oldDropIn   = oldLinkFile + ".d/" + dropInFile
)

// linkMachine stands in for systemd and the network cards.
type linkMachine struct {
	*linkFiles
	release int
	// applied is the file systemd used for each card.
	applied map[string]string
	awake   map[string]bool
	reloads int
	// failures are what the next calls of reload and turnOff return.
	reloadFails error
	stuck       string
}

func newLinkMachine(t *testing.T) *linkMachine {
	t.Helper()
	root := t.TempDir()
	m := &linkMachine{release: 262}
	m.linkFiles = &linkFiles{
		dirs:     []string{root + "/etc", root + "/run", root + "/usr/local/lib", root + "/usr/lib"},
		version:  func(context.Context) (int, error) { return m.release, nil },
		recorded: func(_ context.Context, card string) (string, error) { return m.applied[card], nil },
		reload:   func(context.Context) error { m.reloads++; return m.reloadFails },
		cards:    func() ([]string, error) { return slices.Sorted(maps.Keys(m.applied)), nil },
		turnOff: func(card string) error {
			if card == m.stuck {
				return errors.New("the driver failed")
			}
			m.awake[card] = false
			return nil
		},
	}
	stock := filepath.Join(m.dirs[3], stockName)
	writeFixture(t, stock, stockLinkFile)
	m.applied = map[string]string{testCard: stock}
	m.awake = map[string]bool{testCard: true}
	return m
}

// withOldFile makes the file of an earlier version the active one.
func (m *linkMachine) withOldFile(t *testing.T, contents string) {
	t.Helper()
	writeFixture(t, m.oldPath(), contents)
	m.applied[testCard] = m.oldPath()
}

func (m *linkMachine) write(t *testing.T, dir int, name, contents string) {
	t.Helper()
	writeFixture(t, filepath.Join(m.dirs[dir], name), contents)
}

func (m *linkMachine) mustAllow(t *testing.T) string {
	t.Helper()
	notes, err := m.allow(t.Context(), testCard)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(notes, "\n")
}

func (m *linkMachine) mustDeny(t *testing.T) string {
	t.Helper()
	notes, err := m.deny(t.Context(), testCard)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(notes, "\n")
}

func (m *linkMachine) requireLasts(t *testing.T, want bool) {
	t.Helper()
	lasts, err := m.lasts(t.Context(), testCard)
	if err != nil || lasts != want {
		t.Fatalf("lasts=%t, %v; want %t", lasts, err, want)
	}
}

// requireFiles compares everything in /etc's stand-in.
func (m *linkMachine) requireFiles(t *testing.T, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(m.dirs[0], func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || entry.IsDir() {
			return err
		}
		name := strings.TrimPrefix(path, m.dirs[0]+"/")
		if target, err := os.Readlink(path); err == nil {
			got[name] = "-> " + target
			return nil
		}
		contents, err := os.ReadFile(path) //nolint:gosec // the test's own temporary directory
		if err != nil {
			return fmt.Errorf("read fixture: %w", err)
		}
		got[name] = string(contents)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("files = %q, want %q", got, want)
	}
}

func writeFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireText(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("text = %q, want it to contain %q", text, part)
		}
	}
}

func TestWakingIsAddedToTheActiveLinkFile(t *testing.T) {
	for _, release := range []int{dropInVersion, 262} {
		m := newLinkMachine(t)
		m.release = release
		m.requireLasts(t, false)
		for range 2 {
			if notes := m.mustAllow(t); notes != "" {
				t.Fatalf("notes = %q, want none", notes)
			}
			m.requireFiles(t, map[string]string{stockDropIn: wakeOnContents})
			m.requireLasts(t, true)
		}
		for range 2 {
			if notes := m.mustDeny(t); notes != "" {
				t.Fatalf("notes = %q, want none", notes)
			}
			m.requireFiles(t, map[string]string{})
			m.requireLasts(t, false)
		}
		if m.awake[testCard] {
			t.Fatal("the card still wakes after deny")
		}
	}
}

// The name of a card must never depend on what Mesh writes.
func TestDropInsHoldOnlyTheWakeSetting(t *testing.T) {
	for contents, want := range map[string]string{wakeOnContents: "WakeOnLan=magic", wakeOffContents: "WakeOnLan=off"} {
		lines := slices.DeleteFunc(logicalLines(contents), func(line string) bool { return line == "" })
		if !slices.Equal(lines, []string{"[Link]", want}) {
			t.Errorf("drop-in settings = %q, want only %q", lines, want)
		}
	}
}

func TestNothingIsWrittenWhereADropInCannotWork(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*linkMachine)
		want    string
	}{
		{"old systemd", func(m *linkMachine) { m.release = 247 }, "needs systemd 248 or newer; this machine has 247"},
		{"no link file", func(m *linkMachine) { m.applied[testCard] = "" }, "no systemd .link file applies to lan0"},
		{"removed since", func(m *linkMachine) { m.applied[testCard] = m.oldPath() }, "Restart this machine and run mesh wake allow again"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newLinkMachine(t)
			test.prepare(m)
			requireText(t, m.mustAllow(t), test.want)
			m.requireFiles(t, map[string]string{})
			m.requireLasts(t, false)
		})
	}
}

// Mesh can't know what name a card gets without the old file, so the file stays
// in every case, whatever it holds.
func TestTheOldFileIsNeverChanged(t *testing.T) {
	for name, contents := range map[string]string{
		"as written": emptiedLinkFile,
		"edited":     emptiedLinkFile + "NamePolicy=\nName=lan0\nWakeOnLanPassword=00:11:22:33:44:55\n",
	} {
		t.Run(name, func(t *testing.T) {
			m := newLinkMachine(t)
			m.withOldFile(t, contents)
			notes := m.mustAllow(t)
			requireText(t, notes, m.oldPath(), "could get another name", "reach this machine another way", "run mesh wake allow again")
			if strings.Contains(notes, "00:11") {
				t.Fatalf("notes = %q show the wake password", notes)
			}
			m.requireFiles(t, map[string]string{oldLinkFile: contents})
			m.requireLasts(t, true)

			for range 2 {
				m.mustDeny(t)
				m.requireFiles(t, map[string]string{oldLinkFile: contents, oldDropIn: wakeOffContents})
				m.requireLasts(t, false)
			}
			for range 2 {
				m.mustAllow(t)
				m.requireFiles(t, map[string]string{oldLinkFile: contents, oldDropIn: wakeOnContents})
				m.requireLasts(t, true)
			}
			m.mustDeny(t)
			m.requireFiles(t, map[string]string{oldLinkFile: contents, oldDropIn: wakeOffContents})
		})
	}
}

// After the user removed the old file, its drop-in has no purpose any more.
func TestDenyRemovesTheDropInOfAnOldFileThatIsGone(t *testing.T) {
	m := newLinkMachine(t)
	m.write(t, 0, oldDropIn, wakeOffContents)
	m.mustDeny(t)
	m.requireFiles(t, map[string]string{})
}

// systemd before 248 reads the old file, but no drop-in beside it.
func TestDenyFailsWhereTheOldFileCannotBeOverridden(t *testing.T) {
	m := newLinkMachine(t)
	m.release = 247
	m.withOldFile(t, emptiedLinkFile)
	m.mustAllow(t)
	m.requireLasts(t, true)
	_, err := m.deny(t.Context(), testCard)
	if err == nil {
		t.Fatal("deny succeeded although waking comes back")
	}
	requireText(t, err.Error(), "comes back at the next restart", m.oldPath(), "WakeOnLan=magic")
	m.requireFiles(t, map[string]string{oldLinkFile: emptiedLinkFile})
	if m.awake[testCard] {
		t.Fatal("the card still wakes now")
	}
}

func TestFilesUnderMeshsNameThatMeshDidNotWriteStay(t *testing.T) {
	const names = "[Link]\nNamePolicy=\nName=lan0\n"
	for _, test := range []struct {
		name, contents       string
		allowFails, wakesNow bool
	}{
		{"edited, waking on", names + "WakeOnLan=magic\n", false, true},
		{"edited, waking not set", names, true, false},
		{"empty", "", true, false},
		{"mask", "-> /dev/null", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newLinkMachine(t)
			path := filepath.Join(m.dirs[0], stockDropIn)
			m.write(t, 0, stockDropIn, test.contents)
			if target, link := strings.CutPrefix(test.contents, "-> "); link {
				if err := errors.Join(os.Remove(path), os.Symlink(target, path)); err != nil {
					t.Fatal(err)
				}
			}
			before := map[string]string{stockDropIn: test.contents}

			notes, err := m.allow(t.Context(), testCard)
			if test.allowFails != (err != nil) {
				t.Fatalf("allow = %v, want failure=%t", err, test.allowFails)
			}
			requireText(t, fmt.Sprint(notes, err), "Mesh left "+path)
			m.requireFiles(t, before)
			m.requireLasts(t, test.wakesNow)

			notes, err = m.deny(t.Context(), testCard)
			if test.wakesNow != (err != nil) {
				t.Fatalf("deny = %v, want failure=%t", err, test.wakesNow)
			}
			requireText(t, fmt.Sprint(notes, err), "Mesh left "+path)
			m.requireFiles(t, before)
		})
	}
}

func TestALaterDropInThatWinsIsNamed(t *testing.T) {
	for _, release := range []int{dropInVersion, 255, 262} {
		for dir := range 4 {
			m := newLinkMachine(t)
			m.release = release
			m.write(t, dir, stockName+".d/99-local.conf", "[Link]\nWakeOnLan=off\n")
			requireText(t, m.mustAllow(t), "off again after a restart", filepath.Join(m.dirs[dir], stockName+".d/99-local.conf"))
			m.requireLasts(t, false)
		}
	}
	m := newLinkMachine(t)
	m.write(t, 1, stockName+".d/99-local.conf", "[Link]\nWakeOnLan=magic\n")
	requireText(t, m.mustDeny(t), "comes back at the next restart", "99-local.conf turns it on")
	m.requireLasts(t, true)
}

func TestOtherCardsOfTheSameFile(t *testing.T) {
	m := newLinkMachine(t)
	for _, card := range []string{"lan1", "lan2"} {
		m.applied[card], m.awake[card] = m.applied[testCard], true
	}
	m.applied["lan3"], m.awake["lan3"] = "/usr/lib/systemd/network/10-other.link", true
	requireText(t, m.mustAllow(t), "waking is also on for lan1, lan2")

	// A card that fails doesn't stop the others, and the next run knows it still.
	m.stuck = "lan1"
	if _, err := m.deny(t.Context(), testCard); err == nil {
		t.Fatal("deny succeeded with a card that still wakes")
	}
	if m.awake["lan2"] || m.awake[testCard] {
		t.Fatalf("cards that wake = %v, want only the failed one", m.awake)
	}
	m.stuck = ""
	m.reloadFails = errors.New("udev didn't answer")
	if _, err := m.deny(t.Context(), testCard); err == nil {
		t.Fatal("deny hid the failed reload")
	}
	if want := map[string]bool{testCard: false, "lan1": false, "lan2": false, "lan3": true}; !maps.Equal(m.awake, want) {
		t.Fatalf("cards that wake = %v, want %v", m.awake, want)
	}
	m.reloadFails, m.reloads = nil, 0
	m.mustDeny(t)
	if m.reloads != 1 {
		t.Fatalf("the repeated deny reloaded %d times, want 1", m.reloads)
	}
	m.requireFiles(t, map[string]string{})
}

// The wired card may be unplugged or not in use when permission is taken back.
func TestDenyWithoutAKnownCardTakesBackWhatLasts(t *testing.T) {
	m := newLinkMachine(t)
	if m.leftSettings() {
		t.Fatal("settings are left before anything was written")
	}
	m.mustAllow(t)
	if !m.leftSettings() {
		t.Fatal("the drop-in doesn't count as left")
	}
	if _, err := m.deny(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if m.awake[testCard] || m.leftSettings() {
		t.Fatalf("wakes=%t left=%t, want neither", m.awake[testCard], m.leftSettings())
	}
	m.withOldFile(t, emptiedLinkFile)
	if !m.leftSettings() {
		t.Fatal("the old file doesn't count as left")
	}
	if _, err := m.deny(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	m.requireLasts(t, false)
	if m.leftSettings() {
		t.Fatal("the overridden old file still counts as left")
	}
}

func TestLinkSettingIsReadAsSystemdReadsIt(t *testing.T) {
	for _, test := range []struct {
		name, contents string
		before, want   bool
	}{
		{"on", "[Link]\nWakeOnLan=magic\n", false, true},
		{"one of several", "[Link]\n WakeOnLan = phy magic \n", false, true},
		{"another mode adds up", "[Link]\nWakeOnLan=phy\n", true, true},
		{"another mode alone", "[Link]\nWakeOnLan=phy\n", false, false},
		{"off", "[Link]\nWakeOnLan=off\n", true, false},
		{"empty", "[Link]\nWakeOnLan=\n", true, false},
		{"last line decides", "[Link]\nWakeOnLan=magic\nWakeOnLan=off\n", false, false},
		{"other section", "[Match]\nWakeOnLan=magic\n", false, false},
		{"comment", "[Link]\n#WakeOnLan=magic\n; WakeOnLan=magic\n", false, false},
		{"continued", "[Link]\nWakeOnLan=phy \\\n# comment\n  magic\n", false, true},
		{"continued into the next setting", "[Link]\nName=a \\\nWakeOnLan=off\n", true, true},
		{"continued at the end", "[Link]\nWakeOnLan=magic \\", false, true},
		{"byte order mark", "\ufeff[Link]\nWakeOnLan=magic\n", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := wakeValue(test.contents, test.before); got != test.want {
				t.Fatalf("on = %t, want %t", got, test.want)
			}
		})
	}
}

func TestADropInHidesTheSameNameInLaterDirectories(t *testing.T) {
	m := newLinkMachine(t)
	m.write(t, 3, stockName+".d/99-vendor.conf", "[Link]\nWakeOnLan=off\n")
	m.write(t, 3, stockName+".d/.hidden.conf", "[Link]\nWakeOnLan=off\n")
	m.mustAllow(t)
	m.requireLasts(t, false)
	m.write(t, 1, stockName+".d/99-vendor.conf", "")
	m.requireLasts(t, true)
}
