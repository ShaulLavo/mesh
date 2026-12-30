package wake

import "testing"

// A board that lists the NIC as a disabled wake source ignores the packet no
// matter how the driver is armed, so the state has to be read, not assumed.
func TestFirmwareWakeStateReadsTheNICsOwnPCISlot(t *testing.T) {
	wakeup := []byte(`Device	S-state	  Status   Sysfs node
PEG1	  S4	*enabled   pci:0000:00:01.0
GLAN	  S4	*enabled   pci:0000:00:1f.6
XHCI	  S4	*disabled  pci:0000:00:14.0
`)
	for _, testCase := range []struct{ slot, want string }{
		{"pci:0000:00:1f.6", "enabled"},
		{"pci:0000:00:14.0", "disabled"},
		{"pci:0000:00:99.9", ""},
	} {
		if got := parseACPIWakeup(wakeup, testCase.slot); got != testCase.want {
			t.Errorf("parseACPIWakeup(%q) = %q, want %q", testCase.slot, got, testCase.want)
		}
	}
}
