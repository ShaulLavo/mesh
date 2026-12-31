package wake

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// The tests in wake_test run the command line, which imports this package.
const (
	WakeOnMagic    = unix.WAKE_MAGIC
	WakeOnSecureOn = wakeMagicSecure
	WakeOnPhy      = 1 << 0 // WAKE_PHY in linux/ethtool.h
	DropInFile     = dropInFile
	OldLinkFile    = oldLinkFile
	WakeOnSetting  = wakeOnContents
	WakeOffSetting = wakeOffContents
	FakeCardName   = "mesh-test0"
)

// FakeCard stands in for the only network card of the machine.
type FakeCard struct {
	Modes uint32
	// Refuses answers a request with an error, Keeps ignores it.
	Refuses, Keeps bool
	Unsupported    bool
}

func UseCard(t *testing.T, mac string) *FakeCard {
	t.Helper()
	address, err := net.ParseMAC(mac)
	if err != nil {
		t.Fatal(err)
	}
	card := &FakeCard{}
	interfaces, control := listInterfaces, controlCard
	t.Cleanup(func() { listInterfaces, controlCard = interfaces, control })
	listInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{{Name: FakeCardName, HardwareAddr: address}}, nil
	}
	controlCard = func(_ string, info *ethtoolWolInfo) error { return card.control(info) }
	return card
}

func (c *FakeCard) control(info *ethtoolWolInfo) error {
	if c.Unsupported {
		return ErrArmUnsupported
	}
	if info.Cmd == unix.ETHTOOL_GWOL {
		info.Supported, info.Wolopts = WakeOnMagic|WakeOnPhy, c.Modes
		return nil
	}
	if !c.Keeps {
		c.Modes = info.Wolopts
	}
	if c.Refuses {
		return errors.New("the driver refused")
	}
	return nil
}

// FailInterfaces makes the list of network interfaces unavailable.
func FailInterfaces(t *testing.T, failure error) {
	t.Helper()
	before := listInterfaces
	t.Cleanup(func() { listInterfaces = before })
	listInterfaces = func() ([]net.Interface, error) { return nil, failure }
}

// UseSystemRoot moves systemd's directories and the kernel's list of cards to
// root and returns the directory that Mesh writes in.
func UseSystemRoot(t *testing.T, root string) string {
	t.Helper()
	before := systemRoot
	systemRoot = root
	t.Cleanup(func() { systemRoot = before })
	if err := os.MkdirAll(filepath.Join(root, networkClass), 0o700); err != nil {
		t.Fatal(err)
	}
	return root + linkDir
}
