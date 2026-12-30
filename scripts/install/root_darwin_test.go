package install

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRootDarwinInstallerActivatesLikeTheEmbeddedOne(t *testing.T) {
	for _, tt := range []struct {
		name, mode, problem                     string
		removal, failures                       int
		installed, binaryChanged                bool
		wantBootstraps, wantBootouts, wantWaits int
	}{
		{name: "launchd refuses while the old job is torn down", removal: 3, failures: 2, wantBootstraps: 3, wantBootouts: 1, wantWaits: 5},
		{name: "launchd never accepts the job", mode: "bootstrap-fails", problem: "Bootstrap failed: 5: fixture input/output error", wantBootstraps: 20, wantBootouts: 1, wantWaits: 19},
		{name: "a new binary keeps the job loaded", installed: true, binaryChanged: true, mode: "bootstrap-fails"},
		{name: "nothing changed", installed: true, mode: "bootstrap-fails"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newInstallerDefaultsFixture(t, "darwin")
			if tt.installed {
				if output, err := f.runRoot(t, false, false); err != nil {
					t.Fatalf("first installation: %v\n%s", err, output)
				}
			}
			if tt.binaryChanged {
				f.write(t, filepath.Join(f.home, ".local", "bin", "mesh"), "#!/bin/sh\nexit 0\n")
			}
			launchd := t.TempDir()
			f.write(t, filepath.Join(f.tools, "launchctl"), launchctlFixture)
			f.write(t, filepath.Join(f.tools, "sleep"), "#!/bin/sh\nprintf 'sleep %s\\n' \"$*\" >>\"$LAUNCHCTL_FIXTURE/calls\"\n")
			for name, content := range map[string]string{
				"loaded": "", "other-removal": "0", "removal": strconv.Itoa(tt.removal), "failures": strconv.Itoa(tt.failures),
			} {
				f.write(t, filepath.Join(launchd, name), content)
			}
			t.Setenv("LAUNCHCTL_FIXTURE", launchd)
			t.Setenv("LAUNCHCTL_MODE", tt.mode)

			output, err := f.runRoot(t, false, false)
			if tt.problem == "" && err != nil {
				t.Fatalf("installer failed: %v\n%s", err, output)
			}
			if tt.problem != "" && (err == nil || !strings.Contains(output, tt.problem)) {
				t.Fatalf("want a failure that contains %q; got %v\n%s", tt.problem, err, output)
			}
			calls, err := os.ReadFile(filepath.Join(launchd, "calls")) //nolint:gosec // fixture call log beneath t.TempDir
			if err != nil {
				t.Fatal(err)
			}
			counts := make(map[string]int)
			for line := range strings.SplitSeq(string(calls), "\n") {
				command, _, _ := strings.Cut(line, " ")
				counts[command]++
			}
			if counts["bootstrap"] != tt.wantBootstraps || counts["bootout"] != tt.wantBootouts || counts["sleep"] != tt.wantWaits {
				t.Fatalf("bootstrap %d, bootout %d, sleep %d; want %d, %d, %d:\n%s", counts["bootstrap"], counts["bootout"], counts["sleep"], tt.wantBootstraps, tt.wantBootouts, tt.wantWaits, calls)
			}
			_, loadedErr := os.Stat(filepath.Join(launchd, "loaded"))
			_, markerErr := os.Stat(filepath.Join(f.home, ".local", "state", "mesh", "activation.pending"))
			if failed := tt.problem != ""; os.IsNotExist(loadedErr) != failed || os.IsNotExist(markerErr) == failed {
				t.Fatalf("after failure=%t: loaded: %v, retry marker: %v", failed, loadedErr, markerErr)
			}
		})
	}
}
