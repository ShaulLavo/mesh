package wake

import (
	"context"
	"maps"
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
	systemLinkDir = "/etc/systemd/network"
)

// This asks the real systemd about a real card and changes neither: the files
// lie in a memory filesystem that only a private mount namespace sees.
func TestSystemdAppliesTheDropInToARealCard(t *testing.T) {
	switch os.Getenv(namespaceTest) {
	case "":
		t.Skipf("set %s=1 on a machine with systemd %d or newer and a renamed network card", namespaceTest, dryRunVersion)
	case insideTest:
		runNamespaceCases(t)
		return
	}
	before := listLinkDir(t)
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSystemdAppliesTheDropInToARealCard$", "-test.v") //nolint:gosec // this test binary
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
	if after := listLinkDir(t); after != before {
		t.Fatalf("%s changed from %q to %q", systemLinkDir, before, after)
	}
}

func listLinkDir(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(systemLinkDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return strings.Join(names, " ")
}

func renamedCard(t *testing.T) (device, mac string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(networkClass, "*", "device"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		card := filepath.Dir(path)
		assigned, _ := os.ReadFile(filepath.Join(card, "name_assign_type")) //nolint:gosec // sysfs
		_, wireless := os.Stat(filepath.Join(card, "wireless"))
		if strings.TrimSpace(string(assigned)) != nameChanged || wireless == nil {
			continue
		}
		address, err := os.ReadFile(filepath.Join(card, "address")) //nolint:gosec // sysfs
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Base(card), strings.TrimSpace(string(address))
	}
	t.Fatal("this machine has no wired card that udev renamed")
	return "", ""
}

func runNamespaceCases(t *testing.T) {
	device, mac := renamedCard(t)
	old := func(settings string) string {
		return "[Match]\nMACAddress=" + mac + "\n\n[Link]\n" + settings + "WakeOnLan=magic\n"
	}
	own := func(settings string) string { return "[Match]\nMACAddress=" + mac + "\n\n[Link]\n" + settings }
	const later = "95-own.link"
	for _, test := range []struct {
		name      string
		files     map[string]string
		wantName  string
		wantFiles string
		wantNote  string
	}{
		{"nothing there", nil, device, "99-default.link.d/90-mesh-wake.conf", ""},
		{"old file, same name", map[string]string{oldLinkFile: old("")}, device, "99-default.link.d/90-mesh-wake.conf", ""},
		{"old file, other name", map[string]string{oldLinkFile: old(""), later: own("Name=mesh9\n")}, "", oldLinkFile + " " + later, "would be named mesh9"},
		{"old file, name not told", map[string]string{oldLinkFile: old(""), later: own("Description=none\n")}, "", oldLinkFile + " " + later, "doesn't tell which name"},
		{"old file, edited by hand", map[string]string{oldLinkFile: old("Name=mesh8\n")}, "mesh8", oldLinkFile, "Name=mesh8"},
		{"own drop-in with a name", map[string]string{"99-default.link.d/name.conf": "[Link]\nNamePolicy=\nName=mesh7\n"}, "mesh7", "99-default.link.d/90-mesh-wake.conf 99-default.link.d/name.conf", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := unix.Mount("tmpfs", systemLinkDir, "tmpfs", 0, ""); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := unix.Unmount(systemLinkDir, unix.MNT_DETACH); err != nil {
					t.Error(err)
				}
			}()
			for path, contents := range test.files {
				writeFixture(t, filepath.Join(systemLinkDir, path), contents)
			}
			checkRealCard(t, device, mac, test.wantName, test.wantFiles, test.wantNote)
		})
	}
}

func checkRealCard(t *testing.T, device, mac, wantName, wantFiles, wantNote string) {
	t.Helper()
	links := systemLinkFiles()
	links.reload = func(context.Context) error { return nil }
	for range 2 {
		notes, err := links.persist(t.Context(), device)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(notes, "\n")
		if (wantNote == "") != (text == "") || !strings.Contains(text, wantNote) {
			t.Fatalf("notes = %q, want %q", text, wantNote)
		}
		if got := sortedFiles(t); got != wantFiles {
			t.Fatalf("files = %q, want %q", got, wantFiles)
		}
	}
	lasts, err := links.persists(t.Context(), mac, device)
	if err != nil || !lasts {
		t.Fatalf("lasts=%t, %v; want true", lasts, err)
	}
	link, err := links.atBoot(t.Context(), device, "")
	if err != nil || link.name != wantName {
		t.Fatalf("at boot = %+v, %v; want name %q", link, err, wantName)
	}
	t.Logf("systemd: %+v", link)
}

func sortedFiles(t *testing.T) string {
	t.Helper()
	return strings.Join(slices.Sorted(maps.Keys(readFiles(t, systemLinkDir))), " ")
}
