package wake

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const (
	// namespaceTest turns on the test that asks the machine's own systemd.
	namespaceTest = "MESH_TEST_WAKE_NAMESPACE"
	insideTest    = "inside"
	// dryRunVersion is the first release whose "udevadm test-builtin" changes
	// nothing on the card.
	dryRunVersion = 256
)

// Mesh reads drop-ins in the order that systemd uses. This compares both for a
// real card. It changes neither card nor files: the files lie in memory
// filesystems that only a private mount namespace sees.
func TestSystemdReadsTheSameDropIns(t *testing.T) {
	switch os.Getenv(namespaceTest) {
	case "":
		t.Skipf("set %s=1 on a machine with systemd %d or newer and a wired card", namespaceTest, dryRunVersion)
	case insideTest:
		compareDropIns(t)
		return
	}
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSystemdReadsTheSameDropIns$", "-test.v") //nolint:gosec // this test binary
	command.Env = append(os.Environ(), namespaceTest+"="+insideTest)
	command.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  unix.CLONE_NEWUSER | unix.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	output, err := command.CombinedOutput()
	t.Logf("%s", output)
	if err != nil {
		t.Fatal(err)
	}
}

func compareDropIns(t *testing.T) {
	version, err := systemdVersion(t.Context())
	if err != nil || version < dryRunVersion {
		t.Fatalf("systemd %d, %v; asking it would change the card", version, err)
	}
	links := systemLinkFiles()
	card, mac := wiredCard(t)
	// /run/systemd/network often doesn't exist, so its parent is covered.
	for _, dir := range []string{links.dirs[0], filepath.Dir(links.dirs[1])} {
		if err := unix.Mount("tmpfs", dir, "tmpfs", 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	file := askedLinkFile(t, card)
	extra := filepath.Base(file.path) + ".d/"
	writeFixture(t, filepath.Join(links.dirs[0], extra+dropInFile), wakeOnContents)
	writeFixture(t, filepath.Join(links.dirs[0], extra+"99-both.conf"), "[Link]\nMTUBytes=1500\n")
	writeFixture(t, filepath.Join(links.dirs[1], extra+"99-both.conf"), "[Link]\nWakeOnLan=off\n")
	writeFixture(t, filepath.Join(links.dirs[1], extra+"10-first.conf"), "[Link]\nWakeOnLan=off\n")
	writeFixture(t, filepath.Join(links.dirs[1], extra+".hidden.conf"), "[Link]\nWakeOnLan=off\n")
	requireSameDropIns(t, links, card, file.path)

	writeFixture(t, links.oldPath(), "[Match]\nMACAddress="+mac+"\n\n[Link]\nWakeOnLan=magic\n")
	writeFixture(t, links.dropInPath(links.oldPath()), wakeOffContents)
	requireSameDropIns(t, links, card, links.oldPath())
}

type askedFile struct {
	path    string
	dropIns []string
}

func askedLinkFile(t *testing.T, card string) askedFile {
	t.Helper()
	output, err := runCommand(t.Context(), "udevadm", "test-builtin", "--action=add", "net_setup_link", filepath.Join(networkClass, card))
	if err != nil {
		t.Fatal(err)
	}
	return askedFile{
		path:    outputValue(output, "ID_NET_LINK_FILE"),
		dropIns: strings.Split(outputValue(output, "ID_NET_LINK_FILE_DROPINS"), ":"),
	}
}

func requireSameDropIns(t *testing.T, links *linkFiles, card, file string) {
	t.Helper()
	asked := askedLinkFile(t, card)
	own := links.dropInsOf(file)
	t.Logf("systemd: %+v", asked)
	if asked.path != file || !slices.Equal(asked.dropIns, own) {
		t.Fatalf("systemd reads %+v, Mesh reads %s with %q", asked, file, own)
	}
}

func wiredCard(t *testing.T) (card, mac string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(networkClass, "*", "device"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		dir := filepath.Dir(path)
		if _, err := os.Stat(filepath.Join(dir, "wireless")); err == nil {
			continue
		}
		address, err := os.ReadFile(filepath.Join(dir, "address")) //nolint:gosec // sysfs
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Base(dir), strings.TrimSpace(string(address))
	}
	t.Fatal("this machine has no wired card")
	return "", ""
}
