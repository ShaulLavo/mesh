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

const testMAC = "c8:7f:54:56:f7:47"

const stockLinkFile = `[Match]
OriginalName=*

[Link]
NamePolicy=keep kernel database onboard slot path
AlternativeNamesPolicy=database onboard slot path
MACAddressPolicy=persistent
`

const oldLinkHeader = "# Managed by Mesh. Written by \"mesh wake allow\"; do not edit by hand.\n"

// copiedLinkFile is what earlier versions wrote for the stock file.
const copiedLinkFile = oldLinkHeader + `
[Match]
MACAddress=` + testMAC + `

[Link]
NamePolicy=keep kernel database onboard slot path
AlternativeNamesPolicy=database onboard slot path
MACAddressPolicy=persistent
WakeOnLan=magic
`

// emptiedLinkFile is what they wrote the second time.
const emptiedLinkFile = oldLinkHeader + "\n[Match]\nMACAddress=" + testMAC + "\n\n[Link]\nWakeOnLan=magic\n"

// linkMachine stands in for systemd on a machine whose card is called lan0.
type linkMachine struct {
	*linkFiles
	release int
	// stock is the file that applies when nothing in dir does.
	stock string
	// nameWithoutOld is the name the card gets from stock.
	nameWithoutOld string
	silent         bool
	last           string
	others         []string
	reloads        int
}

func newLinkMachine(t *testing.T) *linkMachine {
	t.Helper()
	stock := filepath.Join(t.TempDir(), "99-default.link")
	writeFixture(t, stock, stockLinkFile)
	m := &linkMachine{release: 262, stock: stock, nameWithoutOld: "lan0", last: stock}
	m.linkFiles = &linkFiles{
		dir:      t.TempDir(),
		version:  func(context.Context) (int, error) { return m.release, nil },
		recorded: func(context.Context, string) (string, error) { return m.last, nil },
		atBoot:   m.answer,
		reload:   func(context.Context) error { m.reloads++; return nil },
		device: func(mac string) (string, error) {
			if mac != testMAC {
				return "", errors.New("no interface has this MAC")
			}
			return "lan0", nil
		},
		cards: func() ([]string, error) { return append([]string{"lan0"}, m.others...), nil },
	}
	return m
}

func (m *linkMachine) answer(_ context.Context, device, hidden string) (bootLink, error) {
	if m.release < dryRunVersion {
		return bootLink{}, errors.New("asking this version changes the running card")
	}
	if m.silent {
		return bootLink{}, errors.New("udevadm failed")
	}
	old, err := os.ReadFile(m.oldPath())
	if err == nil && hidden == "" && device == "lan0" && strings.Contains(string(old), "MACAddress="+testMAC) {
		return bootLink{file: m.oldPath(), asked: true}, nil
	}
	dropIns, err := filepath.Glob(filepath.Join(m.dir, filepath.Base(m.stock)+".d", "*.conf"))
	if err != nil {
		return bootLink{}, fmt.Errorf("list drop-ins: %w", err)
	}
	return bootLink{file: m.stock, dropIns: dropIns, name: m.nameWithoutOld, asked: true}, nil
}

func (m *linkMachine) stockDropIn() string { return m.dropInPath(m.stock) }

func (m *linkMachine) allow(t *testing.T) string {
	t.Helper()
	notes, err := m.persist(t.Context(), "lan0")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(notes, "\n")
}

func (m *linkMachine) lasts(t *testing.T) bool {
	t.Helper()
	lasts, err := m.persists(t.Context(), testMAC, "lan0")
	if err != nil {
		t.Fatal(err)
	}
	return lasts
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

func readFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		contents, err := os.ReadFile(path) //nolint:gosec // the test's own temporary directory
		if err != nil {
			return fmt.Errorf("read fixture: %w", err)
		}
		files[strings.TrimPrefix(path, dir+"/")] = string(contents)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func requireFiles(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	if got := readFiles(t, dir); !maps.Equal(got, want) {
		t.Fatalf("files = %q, want %q", got, want)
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

var onlyDropIn = map[string]string{"99-default.link.d/90-mesh-wake.conf": dropInContents}

func TestWakingIsAddedToTheActiveLinkFile(t *testing.T) {
	m := newLinkMachine(t)
	if m.lasts(t) {
		t.Fatal("waking lasts before anything was written")
	}
	for range 2 {
		if notes := m.allow(t); notes != "" {
			t.Fatalf("notes = %q, want none", notes)
		}
		requireFiles(t, m.dir, onlyDropIn)
	}
	settings := settingLines([]byte(dropInContents))
	if want := []string{"[Link]", "WakeOnLan=magic"}; !slices.Equal(settings, want) {
		t.Fatalf("drop-in settings = %q, want %q", settings, want)
	}
	if !m.lasts(t) || m.reloads != 2 {
		t.Fatalf("lasts=%t reloads=%d, want true and 2", m.lasts(t), m.reloads)
	}
}

// Every state an interrupted run can leave ends as a complete one does.
func TestAnInterruptedAllowIsCompletedByTheNext(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"old file and drop-in":    {oldLinkFile: copiedLinkFile, "99-default.link.d/90-mesh-wake.conf": dropInContents},
		"drop-in of another file": {"99-default.link.d/90-mesh-wake.conf": dropInContents, "10-lan.link.d/90-mesh-wake.conf": dropInContents},
		"damaged drop-in":         {"99-default.link.d/90-mesh-wake.conf": "[Li"},
		"empty directory":         {},
	} {
		t.Run(name, func(t *testing.T) {
			m := newLinkMachine(t)
			if err := os.Mkdir(filepath.Join(m.dir, "99-default.link.d"), 0o700); err != nil {
				t.Fatal(err)
			}
			for path, contents := range files {
				writeFixture(t, filepath.Join(m.dir, path), contents)
			}
			m.allow(t)
			requireFiles(t, m.dir, onlyDropIn)
		})
	}
}

func TestNothingIsWrittenWhereADropInCannotWork(t *testing.T) {
	for _, test := range []struct {
		name    string
		release int
		last    string
		want    string
	}{
		{"old systemd", 247, "/usr/lib/systemd/network/99-default.link", "needs systemd 248 or newer; this machine has 247"},
		{"no udevadm", 0, "", "this machine has no udevadm"},
		{"no link file", 255, "", "no systemd .link file applies to lan0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newLinkMachine(t)
			m.release, m.last = test.release, test.last
			requireText(t, m.allow(t), test.want)
			requireFiles(t, m.dir, map[string]string{})
			if m.lasts(t) || m.reloads != 0 {
				t.Fatalf("lasts=%t reloads=%d, want false and 0", m.lasts(t), m.reloads)
			}
		})
	}
}

// Before 256 asking systemd would change the card, so udev's record decides.
func TestOlderSystemdUsesTheRecordedLinkFile(t *testing.T) {
	m := newLinkMachine(t)
	m.release = dropInVersion
	if notes := m.allow(t); notes != "" {
		t.Fatalf("notes = %q, want none", notes)
	}
	requireFiles(t, m.dir, onlyDropIn)
	if !m.lasts(t) {
		t.Fatal("the drop-in of the recorded file doesn't count")
	}
}

func TestOldFileGoesWhenTheCardKeepsItsName(t *testing.T) {
	for name, contents := range map[string]string{"copied settings": copiedLinkFile, "no settings": emptiedLinkFile} {
		t.Run(name, func(t *testing.T) {
			m := newLinkMachine(t)
			writeFixture(t, m.oldPath(), contents)
			if notes := m.allow(t); notes != "" {
				t.Fatalf("notes = %q, want none", notes)
			}
			requireFiles(t, m.dir, onlyDropIn)
		})
	}
}

func TestOldFileStaysWhenRemovingItCouldCutTheMachineOff(t *testing.T) {
	for _, test := range []struct {
		name     string
		contents string
		prepare  func(*linkMachine)
		want     []string
	}{
		{"other name", emptiedLinkFile, func(m *linkMachine) { m.nameWithoutOld = "enp5s0" }, []string{"uses the network card as lan0 now", "would be named enp5s0 at the next restart"}},
		{"name not told", emptiedLinkFile, func(m *linkMachine) { m.nameWithoutOld = "" }, []string{"systemd doesn't tell which name lan0 gets"}},
		{"systemd fails", emptiedLinkFile, func(m *linkMachine) { m.silent, m.last = true, m.oldPath() }, []string{"systemd doesn't tell which name lan0 gets"}},
		{"older systemd", emptiedLinkFile, func(m *linkMachine) { m.release, m.last = 255, m.oldPath() }, []string{"only systemd 256 or newer can tell", "this machine has 255"}},
		{"setting added by hand", copiedLinkFile + "MTUBytes=9000\n", func(*linkMachine) {}, []string{"settings that", "MTUBytes=9000"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newLinkMachine(t)
			writeFixture(t, m.oldPath(), test.contents)
			test.prepare(m)
			before := readFiles(t, m.dir)
			notes := m.allow(t)
			requireText(t, notes, append(test.want, m.oldPath(), "delete it and restart")...)
			requireFiles(t, m.dir, before)
			if !m.lasts(t) {
				t.Fatal("the old file still turns waking on, but doesn't count")
			}
			_, denied, err := m.forget(t.Context(), "lan0")
			if err != nil {
				t.Fatal(err)
			}
			requireText(t, strings.Join(denied, "\n"), append(test.want, "delete only the line WakeOnLan=magic")...)
			requireFiles(t, m.dir, before)
		})
	}
}

func TestDropInsOfTheOldFileCountAsEditedByHand(t *testing.T) {
	m := newLinkMachine(t)
	writeFixture(t, m.oldPath(), copiedLinkFile)
	own := filepath.Join(m.oldPath()+".d", "name.conf")
	writeFixture(t, own, "[Link]\nName=lan0\n")
	requireText(t, m.allow(t), own)
	if _, err := os.Stat(m.oldPath()); err != nil {
		t.Fatal(err)
	}
}

// The old file doesn't apply to this card then, so the drop-in does the work.
func TestOldFileOfAnotherCardStays(t *testing.T) {
	for name, test := range map[string]struct{ contents, want string }{
		"absent card":   {strings.ReplaceAll(emptiedLinkFile, testMAC, "aa:bb:cc:dd:ee:ff"), "aa:bb:cc:dd:ee:ff) isn't there now"},
		"no MAC at all": {"[Match]\nOriginalName=usb*\n", "edited by hand"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newLinkMachine(t)
			writeFixture(t, m.oldPath(), test.contents)
			requireText(t, m.allow(t), test.want)
			want := maps.Clone(onlyDropIn)
			want[oldLinkFile] = test.contents
			requireFiles(t, m.dir, want)
			if !m.lasts(t) {
				t.Fatal("the drop-in doesn't count")
			}
		})
	}
}

func TestARemovedOldFileThatUdevRemembersNeedsARestart(t *testing.T) {
	m := newLinkMachine(t)
	m.release, m.last = 255, m.oldPath()
	requireText(t, m.allow(t), "Restart this machine and run mesh wake allow again")
	requireFiles(t, m.dir, map[string]string{})
	if m.lasts(t) {
		t.Fatal("a file that is gone counts")
	}
}

func TestOtherCardsOfTheSameFileAreNamed(t *testing.T) {
	m := newLinkMachine(t)
	m.others = []string{"lan1", "lan2"}
	requireText(t, m.allow(t), "waking is also on for lan1, lan2", m.stock)
	others, notes, err := m.forget(t.Context(), "lan0")
	if err != nil || len(notes) != 0 || !slices.Equal(others, m.others) {
		t.Fatalf("forget = %q, %q, %v; want the other cards", others, notes, err)
	}
	requireFiles(t, m.dir, map[string]string{})
}

func TestDenyRemovesOnlyWhatMeshWrote(t *testing.T) {
	m := newLinkMachine(t)
	mine := map[string]string{
		"10-lan.link":                 "[Match]\nMACAddress=aa:bb:cc:dd:ee:ff\n[Link]\nWakeOnLan=magic\n",
		"99-default.link.d/name.conf": "[Link]\nName=lan0\n",
	}
	for path, contents := range mine {
		writeFixture(t, filepath.Join(m.dir, path), contents)
	}
	m.allow(t)
	if _, err := os.Stat(m.stockDropIn()); err != nil {
		t.Fatal(err)
	}
	reloads := m.reloads
	for range 2 {
		if _, _, err := m.forget(t.Context(), "lan0"); err != nil {
			t.Fatal(err)
		}
		requireFiles(t, m.dir, mine)
	}
	if m.lasts(t) || m.reloads != reloads+1 {
		t.Fatalf("lasts=%t reloads=%d, want false and one reload", m.lasts(t), m.reloads-reloads)
	}
}

// The lines are systemd 262's answers for a real card.
func TestSystemdsAnswerGivesTheNameAtBoot(t *testing.T) {
	const stock = "\nID_NET_LINK_FILE=/usr/lib/systemd/network/99-default.link\nID_NET_NAME=lan0\n"
	for _, test := range []struct {
		name, output string
		kernelNamed  bool
		want         string
	}{
		{"policy", `lan0: Policy *path* yields "enp0s31f6".` + stock, false, "enp0s31f6"},
		{"setting", `lan0: Policies didn't yield a name, using specified Name=office.` + stock, false, "office"},
		{"kernel's name stays", `lan0: Policies didn't yield a name and Name= is not given, not renaming.` + stock, true, "lan0"},
		{"kernel's name is predictable", `lan0: Policy *kernel*: keeping predictable kernel name` + stock, true, "lan0"},
		{"changed name isn't given again", `lan0: Policies didn't yield a name and Name= is not given, not renaming.` + stock, false, ""},
		{"current name only", `lan0: Policy *keep*: keeping existing userspace name` + stock, false, ""},
		{"unknown words", stock, true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			link := parseBootLink([]byte(test.output), "lan0", test.kernelNamed)
			if link.name != test.want || link.file != "/usr/lib/systemd/network/99-default.link" || !link.asked {
				t.Fatalf("answer = %+v, want name %q", link, test.want)
			}
		})
	}
	link := parseBootLink([]byte("ID_NET_LINK_FILE=/a.link\nID_NET_LINK_FILE_DROPINS=/a.link.d/1.conf:/a.link.d/2.conf\n"), "lan0", false)
	if want := []string{"/a.link.d/1.conf", "/a.link.d/2.conf"}; !slices.Equal(link.dropIns, want) {
		t.Fatalf("drop-ins = %q, want %q", link.dropIns, want)
	}
}
