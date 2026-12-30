// Package testdomains configures isolated naming fixtures for test processes.
package testdomains

import (
	"os"
	"path/filepath"

	"github.com/shaul/mesh/internal/domainpolicy"
)

// Setup gives this process the test domains. The policy is read from its file
// once, so Setup removes the file again: many test processes exit or are killed
// without a chance to clean up later.
func Setup() {
	dir, err := os.MkdirTemp("", "mesh-test-domains-")
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			panic(err)
		}
	}()
	path := filepath.Join(dir, "domains.json")
	if err := os.WriteFile(path, []byte(`{"primary":"mesh.test","aliases":["old.test"],"legacyCertificateDomain":"mesh.test"}`), 0600); err != nil {
		panic(err)
	}
	if err := domainpolicy.Initialize(path); err != nil {
		panic(err)
	}
}
