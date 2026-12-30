package wake

import (
	"errors"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// The tests in wake_test run the command line, which imports this package.
const (
	WakeOnMagic = unix.WAKE_MAGIC
	WakeOnPhy   = 1 << 0 // WAKE_PHY in linux/ethtool.h
)

// FakeCard stands in for the only network card of the machine.
type FakeCard struct {
	Modes   uint32
	Refuses bool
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
		return []net.Interface{{Name: "mesh-test0", HardwareAddr: address}}, nil
	}
	controlCard = func(_ string, info *ethtoolWolInfo) error {
		if info.Cmd == unix.ETHTOOL_GWOL {
			info.Supported, info.Wolopts = WakeOnMagic|WakeOnPhy, card.Modes
			return nil
		}
		if card.Refuses {
			return errors.New("the driver refused")
		}
		card.Modes = info.Wolopts
		return nil
	}
	return card
}

// UseLinkDir moves the network files to dir and returns the path of Mesh's.
func UseLinkDir(t *testing.T, dir string) string {
	t.Helper()
	before := linkDir
	linkDir = dir
	t.Cleanup(func() { linkDir = before })
	return linkFilePath()
}
