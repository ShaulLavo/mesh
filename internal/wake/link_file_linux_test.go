package wake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	linkTestMAC      = "c8:7f:54:56:f7:47"
	linkTestDevice   = "enp5s0"
	stockNamePolicy  = "NamePolicy=keep kernel database onboard slot path"
	bareMeshLinkFile = "[Match]\nMACAddress=" + linkTestMAC + "\n\n[Link]\nWakeOnLan=magic\n"
)

// linkFixture is a machine whose .link files, interface attributes and udev
// record all live in temporary directories.
type linkFixture struct {
	t                   *testing.T
	admin, vendor, udev string
}

func newLinkFixture(t *testing.T) *linkFixture {
	t.Helper()
	fixture := &linkFixture{t: t, admin: t.TempDir(), vendor: t.TempDir(), udev: filepath.Join(t.TempDir(), "properties")}
	previousAdmin, previousVendor, previousClass := linkDir, vendorLinkDirs, sysClassNet
	linkDir, vendorLinkDirs, sysClassNet = fixture.admin, []string{fixture.vendor}, t.TempDir()
	t.Cleanup(func() { linkDir, vendorLinkDirs, sysClassNet = previousAdmin, previousVendor, previousClass })

	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = info ]; then cat '" + fixture.udev + "'; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "udevadm"), []byte(script), 0o755); err != nil { //nolint:gosec // the stand-in has to be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	fixture.write(fixture.vendor, "80-container-ve.link", "[Match]\nKind=veth\nOriginalName=ve-*\n\n[Link]\nNamePolicy=keep\n")
	fixture.write(fixture.vendor, "73-usb-net-by-mac.link", "[Match]\nPath=*-usb-*\n\n[Link]\nNamePolicy=mac\n")
	fixture.write(fixture.vendor, "99-default.link", "[Match]\nOriginalName=*\n\n[Link]\n"+stockNamePolicy+"\nMACAddressPolicy=persistent\n")
	fixture.nameAssignedBy("4")
	fixture.boot(filepath.Join(fixture.vendor, "99-default.link"))
	return fixture
}

func (f *linkFixture) write(directory, name, contents string) {
	f.t.Helper()
	path := filepath.Join(directory, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // mirrors the real directory mode
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil { //nolint:gosec // mirrors the real file mode
		f.t.Fatal(err)
	}
}

// boot makes udev record the file that governed the NIC when it appeared.
func (f *linkFixture) boot(governing string) {
	f.t.Helper()
	f.write(filepath.Dir(f.udev), filepath.Base(f.udev), strings.Join([]string{
		"DEVPATH=/devices/pci0000:00/0000:00:1f.6/net/" + linkTestDevice,
		"INTERFACE=" + linkTestDevice,
		"ID_NET_DRIVER=e1000e",
		"ID_PATH=pci-0000:00:1f.6",
		"ID_NET_LINK_FILE=" + governing,
	}, "\n")+"\n")
}

func (f *linkFixture) nameAssignedBy(kind string) {
	f.t.Helper()
	f.write(filepath.Join(sysClassNet, linkTestDevice), "name_assign_type", kind+"\n")
}

func (f *linkFixture) arm() string {
	f.t.Helper()
	if err := writeLinkFile(f.t.Context(), linkTestMAC, linkTestDevice); err != nil {
		f.t.Fatal(err)
	}
	contents, err := os.ReadFile(linkFilePath())
	if err != nil {
		f.t.Fatal(err)
	}
	return string(contents)
}

func requireSetting(t *testing.T, contents, want string) {
	t.Helper()
	if !slicesContain(strings.Split(contents, "\n"), want) {
		t.Fatalf("link file lost %q:\n%s", want, contents)
	}
}

// After a reboot udev names Mesh's own file as the governing one. Arming again
// must not take that as "nothing to inherit": the NIC would come up under the
// kernel's name at the next boot.
func TestArmingAgainAfterARebootKeepsTheLinkSettings(t *testing.T) {
	fixture := newLinkFixture(t)
	first := fixture.arm()
	requireSetting(t, first, stockNamePolicy)

	fixture.boot(linkFilePath())
	fixture.write(fixture.admin, linkFile, first+"MTUBytes=9000\n")
	again := fixture.arm()
	requireSetting(t, again, stockNamePolicy)
	requireSetting(t, again, "MACAddressPolicy=persistent")
	requireSetting(t, again, "MTUBytes=9000")
	if strings.Count(again, "WakeOnLan=") != 1 {
		t.Fatalf("want one WakeOnLan setting:\n%s", again)
	}
}

// "wake deny" removes the file, but udev remembers it until the next boot.
func TestArmingAfterDenyTakesTheSettingsOfTheNextMatchingFile(t *testing.T) {
	fixture := newLinkFixture(t)
	fixture.boot(linkFilePath())
	fixture.write(fixture.admin, "10-other-card.link", "[Match]\nMACAddress=aa:bb:cc:dd:ee:ff\n\n[Link]\nName=other0\n")
	fixture.write(fixture.admin, "20-wifi.link", "[Match]\nType=wlan\n\n[Link]\nName=wifi0\n")
	fixture.write(fixture.admin, "30-masked.link", "")
	contents := fixture.arm()
	requireSetting(t, contents, stockNamePolicy)
	if strings.Contains(contents, "\nName=") {
		t.Fatalf("inherited another card's name:\n%s", contents)
	}
}

func TestArmingTakesTheSettingsOfAFileThatNamesTheCard(t *testing.T) {
	fixture := newLinkFixture(t)
	fixture.boot(linkFilePath())
	fixture.write(fixture.admin, "10-lan.link", "[Match]\nPermanentMACAddress=C8-7F-54-56-F7-47\nDriver=e1000*\n\n[Link]\nName=lan0\n")
	requireSetting(t, fixture.arm(), "Name=lan0")
}

// Earlier versions wrote a file without the inherited settings. It heals while
// the NIC still has the name the lost policy gave it.
func TestArmingRestoresSettingsAnEarlierVersionLost(t *testing.T) {
	fixture := newLinkFixture(t)
	fixture.write(fixture.admin, linkFile, bareMeshLinkFile)
	fixture.boot(linkFilePath())
	requireSetting(t, fixture.arm(), stockNamePolicy)
}

// A NIC that already came up under the kernel's name is reachable under that
// name now, so restoring the policy would rename it at the next boot.
func TestArmingLeavesANICWithTheKernelsNameAlone(t *testing.T) {
	fixture := newLinkFixture(t)
	fixture.write(fixture.admin, linkFile, bareMeshLinkFile)
	fixture.boot(linkFilePath())
	fixture.nameAssignedBy("1")
	if contents := fixture.arm(); strings.Contains(contents, "NamePolicy=") {
		t.Fatalf("arming would rename the NIC at the next boot:\n%s", contents)
	}
}

// Guessing wrong renames the NIC, so an unreadable match stops the command
// before the file is written.
func TestArmingRefusesWhenTheGoverningFileIsUnclear(t *testing.T) {
	fixture := newLinkFixture(t)
	fixture.boot(linkFilePath())
	fixture.write(fixture.admin, "10-first-card.link", "[Match]\nOriginalName=eth0\n\n[Link]\nName=lan0\n")
	err := writeLinkFile(t.Context(), linkTestMAC, linkTestDevice)
	if err == nil || !strings.Contains(err.Error(), "10-first-card.link") || !strings.Contains(err.Error(), "mesh wake deny") {
		t.Fatalf("error = %v, want the unclear file and the way out", err)
	}
	if _, err := os.Stat(linkFilePath()); !os.IsNotExist(err) {
		t.Fatalf("link file was written after the refusal: %v", err)
	}
}

// "networkctl edit" changes the default file through a drop-in, which stops
// applying together with the file Mesh replaces.
func TestLinkFileInheritsDropInSettingsAfterTheMainFile(t *testing.T) {
	fixture := newLinkFixture(t)
	fixture.write(fixture.admin, "99-default.link.d/override.conf", "[Link]\nNamePolicy=mac\n")
	contents := fixture.arm()
	stock, override := strings.Index(contents, stockNamePolicy), strings.Index(contents, "NamePolicy=mac")
	if stock < 0 || override < stock {
		t.Fatalf("drop-in settings must follow the main file's:\n%s", contents)
	}
}
