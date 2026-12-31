package testdomains

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/shaul/mesh/internal/domainpolicy"
)

const exitAfterSetup = "MESH_TEST_EXIT_AFTER_SETUP"

func TestMain(m *testing.M) {
	if os.Getenv(exitAfterSetup) != "" {
		Setup()
		fmt.Print(domainpolicy.Primary())
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestSetupLeavesNoFolderInAProcessThatJustExits(t *testing.T) {
	temporary := t.TempDir()
	child := exec.Command(os.Args[0]) //nolint:gosec // this test binary
	child.Env = append(os.Environ(), exitAfterSetup+"=1", "TMPDIR="+temporary)
	output, err := child.CombinedOutput()
	if err != nil || string(output) != "mesh.test" {
		t.Fatalf("process with the test domains = %q %v, want its primary domain", output, err)
	}
	left, err := os.ReadDir(temporary)
	if err != nil || len(left) != 0 {
		t.Fatalf("the process left %v in its temporary folder (%v)", left, err)
	}
}
