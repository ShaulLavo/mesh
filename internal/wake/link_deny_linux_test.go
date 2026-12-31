package wake

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const otherFile = "10-dock.link"

// denyMachine has three waking cards behind two .link files, both with Mesh's
// drop-in. All of them are asleep and without files after a complete deny.
func denyMachine(t *testing.T) *linkMachine {
	t.Helper()
	m := newLinkMachine(t)
	m.write(t, 3, otherFile, stockLinkFile)
	m.applied["lan1"] = m.applied[testCard]
	m.applied["dock0"] = filepath.Join(m.dirs[3], otherFile)
	for _, name := range []string{stockName, otherFile} {
		writeFixture(t, m.dropInPath(name), wakeOnContents)
	}
	m.awake = map[string]bool{testCard: true, "lan1": true, "dock0": true}
	return m
}

func (m *linkMachine) awakeCards() int {
	awake := 0
	for _, on := range m.awake {
		if on {
			awake++
		}
	}
	return awake
}

// Whatever step fails, the error agrees with the cards and the files, and
// repeating the command finishes the work.
func TestDenyIsRepeatableAfterAFailureAtEachStep(t *testing.T) {
	failure := errors.New("no answer")
	both := func(contents string) map[string]string {
		return map[string]string{stockDropIn: contents, otherFile + ".d/" + dropInFile: contents}
	}
	for _, test := range []struct {
		name string
		// fail makes one step fail and returns how to repair it.
		fail  func(*linkMachine) (repair func())
		awake int
		files map[string]string
		want  []string
	}{
		{"list the cards", func(m *linkMachine) func() {
			cards := m.cards
			m.cards = func() ([]wiredCard, error) { return nil, failure }
			return func() { m.cards = cards }
		}, 3, both(wakeOnContents), []string{"no answer"}},
		{"ask udev", func(m *linkMachine) func() {
			recorded := m.recorded
			m.recorded = func(ctx context.Context, card string) (string, error) {
				if card == "lan1" {
					return "", failure
				}
				return recorded(ctx, card)
			}
			return func() { m.recorded = recorded }
		}, 3, both(wakeOnContents), []string{"no answer"}},
		{"udevadm missing", func(m *linkMachine) func() {
			recorded := m.recorded
			m.recorded = func(context.Context, string) (string, error) { return "", exec.ErrNotFound }
			return func() { m.recorded = recorded }
		}, 3, both(wakeOnContents), []string{exec.ErrNotFound.Error()}},
		{"reload", func(m *linkMachine) func() {
			m.reloadFails = failure
			return func() { m.reloadFails = nil }
		}, 3, both(wakeOffContents), []string{"no answer. No card was changed, but these files ask for waking to stay off", stockDropIn, otherFile}},
		{"turn off the first card", func(m *linkMachine) func() {
			m.stuck = testCard
			return func() { m.stuck = "" }
		}, 1, both(wakeOffContents), []string{"waking is still on for lan0: the driver failed", "waking is off for dock0, lan1"}},
		{"turn off another card", func(m *linkMachine) func() {
			m.stuck = "dock0"
			return func() { m.stuck = "" }
		}, 1, both(wakeOffContents), []string{"waking is still on for dock0: the driver failed", "waking is off for lan0, lan1"}},
	} {
		for _, device := range []string{testCard, ""} {
			t.Run(fmt.Sprintf("%s, card %q", test.name, device), func(t *testing.T) {
				m := denyMachine(t)
				repair := test.fail(m)
				for range 2 {
					_, err := m.deny(t.Context(), device)
					if err == nil {
						t.Fatal("deny hid the failure")
					}
					want := test.want
					if device == "" && test.name == "turn off the first card" {
						want = want[:1]
					}
					requireText(t, err.Error(), want...)
					m.requireFiles(t, test.files)
					if got := m.awakeCards(); got != test.awake {
						t.Fatalf("%d cards wake (%v), want %d", got, m.awake, test.awake)
					}
				}
				repair()
				if _, err := m.deny(t.Context(), device); err != nil {
					t.Fatal(err)
				}
				m.requireFiles(t, map[string]string{})
				if m.awakeCards() != 0 {
					t.Fatalf("cards that wake = %v, want none", m.awake)
				}
			})
		}
	}
}

// Mesh's drop-in is the only record of the other cards, so it stays when the new
// one can't be written, as on a full disk. Files can still be moved then.
func TestAFailedWriteKeepsTheDropIn(t *testing.T) {
	m := denyMachine(t)
	write := writeText
	t.Cleanup(func() { writeText = write })
	writeText = func(*os.File, string) (int, error) { return 0, unix.ENOSPC }
	_, err := m.deny(t.Context(), testCard)
	requireText(t, fmt.Sprint(err), otherFile, unix.ENOSPC.Error()+". No card was changed")
	m.requireFiles(t, map[string]string{stockDropIn: wakeOnContents, otherFile + ".d/" + dropInFile: wakeOnContents})
	if m.awakeCards() != 3 {
		t.Fatalf("cards that wake = %v, want all", m.awake)
	}
}

// A new file under Mesh's name may decide a card's name, wherever it lies. It is
// never replaced or hidden, and what is said about the cards is true.
func TestASaveWhileMeshWorksIsKept(t *testing.T) {
	const saved = "[Link]\nNamePolicy=\nName=lan0\n"
	for dir := range 4 {
		// with adds the saved file to what is expected in the first directory.
		with := func(name string, files map[string]string) map[string]string {
			if dir == 0 {
				files[name] = saved
			}
			return files
		}
		// saveWhenListed saves the file after the first look.
		saveWhenListed := func(t *testing.T, m *linkMachine, name string) {
			cards := m.cards
			m.cards = func() ([]wiredCard, error) { m.write(t, dir, name, saved); return cards() }
		}
		stops := func(t *testing.T, m *linkMachine, command func(context.Context, string) ([]string, error), name string) {
			t.Helper()
			awake := maps.Clone(m.awake)
			_, err := command(t.Context(), testCard)
			if err == nil {
				t.Fatal("the command hid that it stopped")
			}
			requireText(t, err.Error(), filepath.Join(m.dirs[dir], name), "changed while Mesh was working")
			if !maps.Equal(m.awake, awake) {
				t.Fatalf("cards that wake = %v, want %v as before", m.awake, awake)
			}
		}
		t.Run(fmt.Sprintf("allow in %d", dir), func(t *testing.T) {
			m := newLinkMachine(t)
			m.awake[testCard] = false
			saveWhenListed(t, m, stockDropIn)
			stops(t, m, m.allow, stockDropIn)
			m.requireFiles(t, with(stockDropIn, map[string]string{}))
		})
		t.Run(fmt.Sprintf("deny replaces in %d", dir), func(t *testing.T) {
			m := newLinkMachine(t)
			m.mustAllow(t)
			saveWhenListed(t, m, stockDropIn)
			stops(t, m, m.deny, stockDropIn)
			m.requireFiles(t, with(stockDropIn, map[string]string{stockDropIn: wakeOnContents}))
		})
		t.Run(fmt.Sprintf("deny creates in %d", dir), func(t *testing.T) {
			m := newLinkMachine(t)
			m.withOldFile(t, emptiedLinkFile)
			saveWhenListed(t, m, oldDropIn)
			stops(t, m, m.deny, oldDropIn)
			m.requireFiles(t, with(oldDropIn, map[string]string{oldLinkFile: emptiedLinkFile}))
		})
		t.Run(fmt.Sprintf("deny cleans up in %d", dir), func(t *testing.T) {
			m := newLinkMachine(t)
			m.mustAllow(t)
			m.turnedOff = func() { m.write(t, dir, stockDropIn, saved) }
			notes, err := m.deny(t.Context(), testCard)
			requireText(t, strings.Join(notes, "\n"), "Mesh changed nothing for "+stockName, filepath.Join(m.dirs[dir], stockDropIn))
			// In /etc, the saved file has taken the place of Mesh's and says
			// nothing about waking.
			if dir == 0 && err != nil {
				t.Fatal(err)
			}
			if dir != 0 {
				requireText(t, fmt.Sprint(err), "waking is off now for lan0", stockDropIn)
			}
			m.requireFiles(t, with(stockDropIn, map[string]string{stockDropIn: wakeOffContents}))
			if m.awake[testCard] {
				t.Fatal("the card still wakes")
			}
		})
	}
}

// A wake setting saved under a name of its own is no reason to stop, but it
// leaves the answer open, also where the first look found nothing.
func TestAWakeSettingSavedMeanwhileIsNamed(t *testing.T) {
	const saved = stockName + ".d/99-local.conf"
	t.Run("allow", func(t *testing.T) {
		m := newLinkMachine(t)
		cards := m.cards
		m.cards = func() ([]wiredCard, error) { m.write(t, 0, saved, "[Link]\nWakeOnLan=off\n"); return cards() }
		requireText(t, m.mustAllow(t), "can't tell whether it is on for lan0 after a restart", saved, "has a g and no s")
	})
	t.Run("deny", func(t *testing.T) {
		m := newLinkMachine(t)
		m.turnedOff = func() { m.write(t, 0, saved, "[Link]\nWakeOnLan=magic\n") }
		for range 2 {
			_, err := m.deny(t.Context(), testCard)
			requireText(t, fmt.Sprint(err), "waking is off now for lan0, but Mesh can't tell", saved, "has neither a g nor an s")
			if m.awake[testCard] {
				t.Fatal("the card still wakes")
			}
		}
	})
}

// The order of the review of 5625b195: a card fails and a new file appears, and
// a second file is in the way while the first already says off.
func TestANewFileIsNamedAlsoWhenAnotherStepFails(t *testing.T) {
	const saved = "[Link]\nNamePolicy=\nName=lan0\n"
	m := denyMachine(t)
	m.stuck = "lan1"
	if _, err := m.deny(t.Context(), testCard); err == nil {
		t.Fatal("deny hid the driver's failure")
	}
	late := filepath.Join(m.dirs[3], stockDropIn)
	cards := m.cards
	m.cards = func() ([]wiredCard, error) { writeFixture(t, late, saved); return cards() }
	awake := maps.Clone(m.awake)
	_, err := m.deny(t.Context(), testCard)
	requireText(t, fmt.Sprint(err), late, "No card was changed, but these files ask for waking to stay off", stockDropIn, otherFile)
	if !maps.Equal(m.awake, awake) {
		t.Fatalf("cards that wake = %v, want %v as before", m.awake, awake)
	}
}

func TestAllowSaysWhatHoldsWhenItFails(t *testing.T) {
	const back = "asks for waking on after a restart; run mesh wake deny"
	for _, test := range []struct {
		name    string
		prepare func(*linkMachine)
		stored  bool
	}{
		{"driver, drop-in stored", func(m *linkMachine) { m.stuck = testCard }, true},
		{"reload", func(m *linkMachine) { m.reloadFails = errors.New("no answer") }, true},
		{"driver, old systemd", func(m *linkMachine) { m.stuck, m.release = testCard, 247 }, false},
		{"driver, no link file", func(m *linkMachine) { m.stuck, m.applied[testCard] = testCard, "" }, false},
		{"driver, no udevadm", func(m *linkMachine) {
			m.stuck = testCard
			m.recorded = func(context.Context, string) (string, error) { return "", exec.ErrNotFound }
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newLinkMachine(t)
			m.awake[testCard] = false
			test.prepare(m)
			notes, err := m.allow(t.Context(), testCard)
			if err == nil || len(notes) != 0 {
				t.Fatalf("allow = %q, %v; want only an error", notes, err)
			}
			if strings.Contains(err.Error(), back) != test.stored {
				t.Fatalf("error = %q, want the drop-in named: %t", err, test.stored)
			}
			want := map[string]string{}
			if test.stored {
				want[stockDropIn] = wakeOnContents
			}
			m.requireFiles(t, want)
			if m.awake[testCard] {
				t.Fatal("the card wakes")
			}
		})
	}
}

func TestAllowWithoutUdevadmSaysThatItCannotTell(t *testing.T) {
	m := newLinkMachine(t)
	m.recorded = func(context.Context, string) (string, error) { return "", exec.ErrNotFound }
	requireText(t, m.mustAllow(t), "can't tell whether waking is on for lan0 after a restart, because udevadm is missing")
	m.requireFiles(t, map[string]string{})
	// Nothing is stored, so deny needs no udev either.
	m.mustDeny(t)
}

// v0.1.374 wrote the file, and the machine hasn't restarted since.
func TestDenyFindsTheCardOfTheOldFileBeforeARestart(t *testing.T) {
	m := newLinkMachine(t)
	m.applied["lan1"], m.applied["lan2"] = m.applied[testCard], m.applied[testCard]
	m.macs = map[string]string{testCard: "02:00:5e:10:00:01", "lan1": "02:00:5e:10:00:02", "lan2": "02:00:5e:10:00:03"}
	m.awake["lan1"], m.awake["lan2"] = true, true
	writeFixture(t, m.oldPath(), "[Match]\n# MACAddress=02:00:5e:10:00:03\n macaddress = 02:00:5E:10:00:01 02:00:5e:10:00:02\n\n[Link]\nMACAddress=02:00:5e:10:00:03\nWakeOnLan=magic\n")
	_, err := m.deny(t.Context(), "")
	requireText(t, fmt.Sprint(err), "waking is off now for lan0, lan1, but Mesh can't tell", m.oldPath())
	if want := map[string]bool{testCard: false, "lan1": false, "lan2": true}; !maps.Equal(m.awake, want) {
		t.Fatalf("cards that wake = %v, want %v", m.awake, want)
	}
}

// Nothing says which card it was, so nothing is said about it either.
func TestDenyWithoutAnyCardPromisesNothing(t *testing.T) {
	m := newLinkMachine(t)
	m.withOldFile(t, emptiedLinkFile)
	m.applied = map[string]string{}
	notes, err := m.deny(t.Context(), "")
	requireText(t, strings.Join(notes, "\n"), NoCardNote)
	requireText(t, fmt.Sprint(err), m.oldPath(), "can't tell whether waking is off after a restart", "sudo ethtool CARD")
	if strings.Contains(err.Error(), "off now") {
		t.Fatalf("error = %q says something about a card that nobody read", err)
	}
}

// Only root may read some directories. A normal user then can't say that
// nothing is left, so the step with root rights has to look.
func TestAnUnreadableDirectoryCountsAsLeft(t *testing.T) {
	m := newLinkMachine(t)
	loop := filepath.Join(m.dirs[0], stockName+".d")
	if err := errors.Join(os.MkdirAll(m.dirs[0], 0o700), os.Symlink(loop, loop)); err != nil {
		t.Fatal(err)
	}
	if !m.leftSettings() {
		t.Fatal("an unreadable directory counts as empty")
	}
	if _, err := m.deny(t.Context(), ""); err == nil || !strings.Contains(err.Error(), loop) {
		t.Fatalf("deny = %v, want the directory", err)
	}
}
