package wake

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

const darwinTestMAC = "02:00:5e:10:00:01"

// powerSettings stands in for pmset. Like the real one, "-g" shows only the
// settings in use, and "-a" changes those for battery and for power.
type powerSettings struct{ dir string }

func usePowerSettings(t *testing.T, inUse, other string) powerSettings {
	t.Helper()
	settings := powerSettings{dir: t.TempDir()}
	settings.write(t, "in-use", inUse, 0o600)
	settings.write(t, "other", other, 0o600)
	settings.write(t, "pmset", `#!/bin/sh
cd "$(dirname "$0")" || exit 1
case "$*" in
-g) cat in-use ;;
"-a womp "[01]) echo " womp $3" | tee in-use >other ;;
*) exit 1 ;;
esac
`, 0o700)

	address, err := net.ParseMAC(darwinTestMAC)
	if err != nil {
		t.Fatal(err)
	}
	command, interfaces := pmset, listInterfaces
	t.Cleanup(func() { pmset, listInterfaces = command, interfaces })
	pmset = filepath.Join(settings.dir, "pmset")
	listInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{{Name: "en9", HardwareAddr: address}}, nil
	}
	return settings
}

func (s powerSettings) write(t *testing.T, name, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func (s powerSettings) requireBoth(t *testing.T, want string) {
	t.Helper()
	for _, name := range []string{"in-use", "other"} {
		got, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("settings %s = %q, want %q", name, got, want)
		}
	}
}

func TestDarwinWakeChangesBatteryAndPower(t *testing.T) {
	const on, off = " womp 1\n", " womp 0\n"
	for name, before := range map[string][2]string{"on in use": {on, off}, "off in use": {off, on}} {
		t.Run("arm, "+name, func(t *testing.T) {
			settings := usePowerSettings(t, before[0], before[1])
			if state, err := Arm(t.Context(), darwinTestMAC); err != nil || !state.Ready() {
				t.Fatalf("Arm = %+v, %v", state, err)
			}
			settings.requireBoth(t, on)
		})
		t.Run("disarm, "+name, func(t *testing.T) {
			settings := usePowerSettings(t, before[0], before[1])
			if state, err := Disarm(t.Context(), darwinTestMAC); err != nil || state.Armed {
				t.Fatalf("Disarm = %+v, %v", state, err)
			}
			settings.requireBoth(t, off)
		})
	}
}

func TestDarwinWithoutAWakeSettingChangesNothing(t *testing.T) {
	const none = " sleep 1\n"
	settings := usePowerSettings(t, none, none)
	if state, err := Arm(t.Context(), darwinTestMAC); !errors.Is(err, ErrArmUnsupported) || state.Supported {
		t.Errorf("Arm = %+v, %v; want it unsupported", state, err)
	}
	if state, err := Disarm(t.Context(), darwinTestMAC); err != nil || state.Supported {
		t.Errorf("Disarm = %+v, %v; want it unsupported, without an error", state, err)
	}
	settings.requireBoth(t, none)
}
