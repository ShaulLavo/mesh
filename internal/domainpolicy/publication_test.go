package domainpolicy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPolicyReadOpenedBeforeAtomicReplacement(t *testing.T) {
	state := t.TempDir()
	dir, err := openPolicyDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	first := initialCatalogPolicy()
	if err := publishPolicyJSON(dir, catalogPolicyFile, first); err != nil {
		t.Fatal(err)
	}
	opened, err := openPolicyFile(dir, catalogPolicyFile, unix.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = opened.Close() }()
	second := first
	second.Generation++
	if err := publishPolicyJSON(dir, catalogPolicyFile, second); err != nil {
		t.Fatal(err)
	}
	if err := validateOpenedPolicyFile(int(opened.Fd()), unix.O_RDONLY); err != nil {
		t.Fatalf("read descriptor opened before replacement: %v", err)
	}
	if err := validateOpenedPolicyFile(int(opened.Fd()), unix.O_RDWR); err == nil {
		t.Fatal("writable policy descriptor accepted after replacement")
	}
	var previous CatalogPolicy
	if err := json.NewDecoder(opened).Decode(&previous); err != nil || previous.CatalogToken != first.CatalogToken {
		t.Fatalf("open snapshot = %+v, %v", previous.CatalogToken, err)
	}
	observed, err := ReadCatalogPolicy(state)
	if err != nil || observed.CatalogToken != second.CatalogToken {
		t.Fatalf("fresh policy read = %+v, %v", observed.CatalogToken, err)
	}
	if err := os.Link(filepath.Join(state, catalogPolicyFile), filepath.Join(state, "extra-link")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCatalogPolicy(state); err == nil {
		t.Fatal("hard-linked policy file accepted")
	}
}

func TestDomainPublicationPreservesLegacyValueEncoding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "domains.json")
	initial := []byte(`{"primary":"mesh.test","aliases":["old.test"],"legacyCertificateDomain":"m\u0065sh.test"}`)
	if err := os.WriteFile(path, initial, 0600); err != nil {
		t.Fatal(err)
	}
	err := WithDomainFile(t.Context(), path, func(file *DomainFile) error {
		return file.Save(Policy{Primary: "new.test", Aliases: []string{"mesh.test", "old.test"}, LegacyCertificateDomain: file.Policy.LegacyCertificateDomain})
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile("domains.json")
	if err != nil || !bytes.Contains(data, []byte(`"m\u0065sh.test"`)) {
		t.Fatalf("excluded legacy bytes changed: %s %v", data, err)
	}
	if err := WithDomainFile(t.Context(), path, func(file *DomainFile) error {
		return file.Save(Policy{Primary: "new.test", Aliases: []string{"mesh.test"}, LegacyCertificateDomain: "mesh.test"})
	}); err == nil {
		t.Fatal("accepted domain was removed")
	}
}
