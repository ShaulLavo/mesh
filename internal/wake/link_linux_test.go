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
	applied     map[string]string
	awake       map[string]bool
	macs        map[string]string
	reloads     int
	reloadFails error
	// stuck is a card whose driver fails. turnedOff runs before each request.
	stuck     string
	turnedOff func()
}

func newLinkMachine(t *testing.T) *linkMachine {
	t.Helper()
	root := t.TempDir()
	m := &linkMachine{release: 262}
	m.linkFiles = &linkFiles{
		dirs:     []string{root + "/etc", root + "/run", root + "/usr/local/lib", root + "/usr/lib"},
		volatile: root + "/run",
		version:  func(context.Context) (int, error) { return m.release, nil },
		recorded: func(_ context.Context, card string) (string, error) { return m.applied[card], nil },
		reload:   func(context.Context) error { m.reloads++; return m.reloadFails },
		cards: func() ([]wiredCard, error) {
			var cards []wiredCard
			for _, name := range slices.Sorted(maps.Keys(m.applied)) {
				cards = append(cards, wiredCard{name: name, mac: m.macs[name]})
			}
			return cards, nil
		},
		turnOn: func(card string) error {
			if card == m.stuck {
				return errors.New("waking is off for " + card + ": the driver failed")
			}
			m.awake[card] = true
			return nil
		},
		turnOff: func(card string) error {
			m.turnedOff()
			if card == m.stuck {
				return errors.New("waking is still on for " + card + ": the driver failed")
			}
			m.awake[card] = false
			return nil
		},
	}
	m.turnedOff, m.macs = func() {}, map[string]string{}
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
	m.awake[testCard] = false
	notes, err := m.allow(t.Context(), testCard)
	if err != nil {
		t.Fatal(err)
	}
	if !m.awake[testCard] {
		t.Fatal("the card doesn't wake after allow")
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

// denyOpen runs a deny that has to fail, because Mesh can't tell the outcome.
func (m *linkMachine) denyOpen(t *testing.T, files ...string) {
	t.Helper()
	_, err := m.deny(t.Context(), testCard)
	if err == nil {
		t.Fatal("deny succeeded although another file has a say")
	}
	requireText(t, err.Error(), append(files, "waking is off now for lan0", "can't tell whether waking is off after a restart", "Keep the other lines", "sudo ethtool lan0")...)
	if slices.ContainsFunc(files, m.isVolatile) != strings.Contains(err.Error(), "run mesh wake deny again then") {
		t.Fatalf("error = %q, want advice for after the restart only for files in /run", err)
	}
	if m.awake[testCard] {
		t.Fatal("the card still wakes now")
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

func TestTheSettingIsStoredBesideTheActiveLinkFile(t *testing.T) {
	m := newLinkMachine(t)
	for run := 1; run <= 2; run++ {
		if notes := m.mustAllow(t); notes != "" || m.reloads != run {
			t.Fatalf("notes=%q reloads=%d, want none and %d", notes, m.reloads, run)
		}
		m.requireFiles(t, map[string]string{stockDropIn: wakeOnContents})
	}
	for range 2 {
		if notes := m.mustDeny(t); notes != "" {
			t.Fatalf("notes = %q, want none", notes)
		}
		m.requireFiles(t, map[string]string{})
	}
	if m.awake[testCard] {
		t.Fatal("the card still wakes after deny")
	}
}

func TestDropInsHoldOnlyTheWakeSetting(t *testing.T) {
	for contents, want := range map[string]string{wakeOnContents: "WakeOnLan=magic", wakeOffContents: "WakeOnLan=off"} {
		if strings.Contains(contents, "restart") {
			t.Errorf("drop-in %q promises something about restarts", contents)
		}
		var lines []string
		for line := range strings.Lines(contents) {
			if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
				lines = append(lines, line)
			}
		}
		if !slices.Equal(lines, []string{"[Link]", want}) {
			t.Errorf("drop-in settings = %q, want only %q", lines, want)
		}
	}
}

func TestNothingIsStoredWhereADropInCannotWork(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*linkMachine)
		want    string
	}{
		{"old systemd", func(m *linkMachine) { m.release = 247 }, "needs systemd 248 or newer; this machine has 247"},
		{"no link file", func(m *linkMachine) { m.applied[testCard] = "" }, "no systemd .link file applies to it"},
		{"removed since", func(m *linkMachine) { m.applied[testCard] = m.oldPath() }, "Restart this machine and run mesh wake allow again"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newLinkMachine(t)
			test.prepare(m)
			requireText(t, m.mustAllow(t), "Warning: waking on lan0 ends with the next restart", test.want)
			m.mustDeny(t)
			m.requireFiles(t, map[string]string{})
		})
	}
}

// Whatever another file says about waking, Mesh names it and doesn't guess.
func TestAnotherFileWithASayLeavesTheAnswerOpen(t *testing.T) {
	for _, test := range []struct {
		name, file, contents string
		dir                  int
	}{
		{"off", stockName + ".d/99-local.conf", "[Link]\nWakeOnLan=off\n", 0},
		{"on", stockName + ".d/10-local.conf", "[Link]\nWakeOnLan=magic\n", 0},
		{"another mode", stockName + ".d/99-local.conf", "[Link]\nWakeOnLan=phy\n", 2},
		{"password", stockName + ".d/99-local.conf", "[Link]\nWakeOnLanPassword=00:11:22:33:44:55\n", 3},
		{"link file", stockName, stockLinkFile + "WakeOnLan=off\n", 0},
		{"gone after a restart", stockName + ".d/50-now.conf", "[Link]\nMTUBytes=1500\n", 1},
		{"link file gone after a restart", stockName, stockLinkFile, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newLinkMachine(t)
			m.applied["lan1"], m.awake["lan1"] = m.applied[testCard], true
			m.write(t, test.dir, test.file, test.contents)
			path := filepath.Join(m.dirs[test.dir], test.file)
			theirs := map[string]string{}
			if test.dir == 0 {
				theirs[test.file] = test.contents
			}
			with := func(contents string) map[string]string {
				files := maps.Clone(theirs)
				files[stockDropIn] = contents
				return files
			}
			for range 2 {
				notes := m.mustAllow(t)
				requireText(t, notes, "Warning: waking is on now, but Mesh can't tell whether it is on for lan0, lan1 after a restart", path, "sudo ethtool lan0")
				if strings.Contains(notes, "also applies") || strings.Contains(notes, "00:11") {
					t.Fatalf("notes = %q promise something or show a password", notes)
				}
				m.requireFiles(t, with(wakeOnContents))
			}
			for range 2 {
				m.denyOpen(t, path)
				m.requireFiles(t, with(wakeOffContents))
			}
			if m.awake["lan1"] {
				t.Fatal("the other card of the file still wakes")
			}
			// Once nothing else has a say, Mesh's file has no purpose either.
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			m.mustDeny(t)
			m.requireFiles(t, map[string]string{})
		})
	}
}

// The card's name can depend on the old file, so it stays, whatever it holds.
func TestTheOldFileIsNeverChanged(t *testing.T) {
	for _, release := range []int{247, 262} {
		m := newLinkMachine(t)
		m.release = release
		contents := emptiedLinkFile + "NamePolicy=\nName=lan0\nWakeOnLanPassword=00:11:22:33:44:55\n"
		m.withOldFile(t, contents)
		notes := m.mustAllow(t)
		requireText(t, notes, m.oldPath()+".d", "can't tell whether", "the name lan0 can depend on it", "reach this machine another way", "look at its other settings")
		if strings.Contains(notes, "00:11") {
			t.Fatalf("notes = %q show the wake password", notes)
		}
		want := map[string]string{oldLinkFile: contents}
		if release >= dropInVersion {
			want[oldDropIn] = wakeOnContents
		}
		m.requireFiles(t, want)
		want[oldDropIn] = wakeOffContents
		for range 2 {
			m.denyOpen(t, m.oldPath())
			m.requireFiles(t, want)
		}
		// The way out that the message names.
		without := strings.ReplaceAll(strings.ReplaceAll(contents, "WakeOnLan=magic\n", ""), "WakeOnLanPassword=00:11:22:33:44:55\n", "")
		writeFixture(t, m.oldPath(), without)
		m.mustDeny(t)
		m.requireFiles(t, map[string]string{oldLinkFile: without})
	}
}

// A file under the name of Mesh's drop-in would be overwritten or hidden.
func TestAForeignFileUnderMeshsNameStopsMesh(t *testing.T) {
	const names = "[Link]\nNamePolicy=\nName=lan0\n"
	for _, test := range []struct {
		name, contents string
		denyFails      bool
	}{
		{"with waking", names + "WakeOnLan=magic\n", true},
		{"without waking", names, false},
		{"empty", "", false},
		{"mask", "-> /dev/null", false},
		{"dangling link", "-> /nowhere", false},
	} {
		for dir := range 4 {
			t.Run(fmt.Sprintf("%s in %d", test.name, dir), func(t *testing.T) {
				m := newLinkMachine(t)
				path := filepath.Join(m.dirs[dir], stockDropIn)
				m.write(t, dir, stockDropIn, test.contents)
				if target, link := strings.CutPrefix(test.contents, "-> "); link {
					if err := errors.Join(os.Remove(path), os.Symlink(target, path)); err != nil {
						t.Fatal(err)
					}
				}
				before := map[string]string{}
				if dir == 0 {
					before[stockDropIn] = test.contents
				}
				requireText(t, m.mustAllow(t), "Mesh changed nothing for "+stockName, path, "can't tell whether")
				m.requireFiles(t, before)
				notes, err := m.deny(t.Context(), testCard)
				if want := test.denyFails || dir == 1; want != (err != nil) {
					t.Fatalf("deny = %v, want failure=%t", err, want)
				}
				requireText(t, strings.Join(notes, "\n"), "Mesh changed nothing for "+stockName, path)
				m.requireFiles(t, before)
			})
		}
	}
}

// Removing Mesh's file would uncover one that was installed under it since.
func TestAForeignFileUnderneathKeepsMeshsFileInPlace(t *testing.T) {
	m := newLinkMachine(t)
	m.mustAllow(t)
	m.write(t, 3, stockDropIn, "[Link]\nName=lan9\n")
	m.denyOpen(t, filepath.Join(m.dirs[0], stockDropIn))
	m.requireFiles(t, map[string]string{stockDropIn: wakeOnContents})
}

func TestALinkedDropInDirectoryStopsMesh(t *testing.T) {
	m := newLinkMachine(t)
	target := t.TempDir()
	linked := filepath.Join(m.dirs[0], stockName+".d")
	if err := errors.Join(os.MkdirAll(m.dirs[0], 0o700), os.Symlink(target, linked)); err != nil {
		t.Fatal(err)
	}
	requireText(t, m.mustAllow(t), "Mesh changed nothing for "+stockName, linked)
	m.mustDeny(t)
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("linked directory holds %v, %v; want nothing", entries, err)
	}
}

func TestANameWithBracketsIsNotAPattern(t *testing.T) {
	const name = "10-lan[1].link"
	m := newLinkMachine(t)
	m.write(t, 3, name, stockLinkFile)
	m.applied[testCard] = filepath.Join(m.dirs[3], name)
	m.mustAllow(t)
	m.requireFiles(t, map[string]string{name + ".d/" + dropInFile: wakeOnContents})
	m.mustDeny(t)
	m.requireFiles(t, map[string]string{})
}

func TestAnUnreadableDirectoryIsReported(t *testing.T) {
	m := newLinkMachine(t)
	// A link to itself can't be read, also not by root.
	loop := filepath.Join(m.dirs[2], stockName+".d")
	if err := errors.Join(os.MkdirAll(m.dirs[2], 0o700), os.Symlink(loop, loop)); err != nil {
		t.Fatal(err)
	}
	for _, command := range []func(context.Context, string) ([]string, error){m.allow, m.deny} {
		if _, err := command(t.Context(), testCard); err == nil || !strings.Contains(err.Error(), loop) {
			t.Fatalf("error = %v, want the directory", err)
		}
	}
	m.requireFiles(t, map[string]string{})
}

func TestAFileIsNeverReplaced(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	writeFixture(t, from, "new")
	writeFixture(t, to, "theirs")
	if err := store(to, wakeOnContents, func() error { return nil }); err == nil || !strings.Contains(err.Error(), "changed while Mesh was working") {
		t.Fatalf("store = %v, want a refusal", err)
	}
	if err := remove(to); err == nil || !strings.Contains(err.Error(), "changed while Mesh was working") {
		t.Fatalf("remove = %v, want a refusal", err)
	}
	if err := discard(from, to); err == nil || !strings.Contains(err.Error(), from) {
		t.Fatalf("discard = %v, want the place of the kept file", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatalf("directory holds %v, %v; want only the two files", entries, err)
	}
	for path, want := range map[string]string{from: "new", to: "theirs"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want { //nolint:gosec // the test's own temporary directory
			t.Fatalf("%s = %q, %v; want %q", path, got, err, want)
		}
	}
}

func TestEveryCardOfTheFileIsTurnedOff(t *testing.T) {
	m := newLinkMachine(t)
	for _, card := range []string{"lan1", "lan2"} {
		m.applied[card], m.awake[card] = m.applied[testCard], true
	}
	m.applied["lan3"], m.awake["lan3"] = "/usr/lib/systemd/network/10-other.link", true
	requireText(t, m.mustAllow(t), "the setting also applies to lan1, lan2")

	if got := m.mustDeny(t); !strings.Contains(got, "also turned waking off for lan1, lan2") {
		t.Fatalf("notes = %q, want the other cards", got)
	}
	if want := map[string]bool{testCard: false, "lan1": false, "lan2": false, "lan3": true}; !maps.Equal(m.awake, want) {
		t.Fatalf("cards that wake = %v, want %v", m.awake, want)
	}
	m.requireFiles(t, map[string]string{})
}

// The wired card may be unplugged or not in use when permission is taken back.
func TestDenyWithoutAKnownCardTakesBackWhatWasStored(t *testing.T) {
	m := newLinkMachine(t)
	if m.leftSettings() {
		t.Fatal("settings are left before anything was written")
	}
	m.mustAllow(t)
	if !m.leftSettings() {
		t.Fatal("the drop-in doesn't count as left")
	}
	notes, err := m.deny(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	requireText(t, strings.Join(notes, "\n"), "Mesh found no wired network card in use", "waking is off there now", testCard)
	if m.awake[testCard] || m.leftSettings() {
		t.Fatalf("wakes=%t left=%t, want neither", m.awake[testCard], m.leftSettings())
	}
}
