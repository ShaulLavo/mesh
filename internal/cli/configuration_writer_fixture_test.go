package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/shaul/mesh/internal/domainpolicy"
	"github.com/shaul/mesh/internal/paths"
)

type localDomainValue struct {
	Present bool
	Policy  domainpolicy.Policy
}

func (v localDomainValue) Digest() string { return v.Policy.Digest() }

type feedConfigFile struct {
	dir      *os.File
	path     string
	contents []byte
	value    dashboardFeedValue
}

func (f *feedConfigFile) Value() dashboardFeedValue { return f.value }
func (f *feedConfigFile) Save(value dashboardFeedValue) error {
	next, err := replaceFeedValue(f.contents, value)
	if err != nil {
		return err
	}
	if len(next) > clientConfigLimit {
		return errors.New("host config exceeds 2 MiB")
	}
	if _, err = validatedFeedConfig(next, f.path); err != nil {
		return err
	}
	if err = publishClientConfig(f.dir, next, syncClientConfig); err != nil {
		return err
	}
	f.contents, f.value = next, value
	return nil
}
func (f *feedConfigFile) Settle() error {
	if err := syncClientConfig(f.dir); err != nil {
		return err
	}
	for path := filepath.Dir(f.path); ; path = filepath.Dir(path) {
		root, err := os.OpenRoot(path)
		if err != nil {
			return fmt.Errorf("open configuration parent: %w", err)
		}
		dir, err := root.Open(".")
		_ = root.Close()
		if err != nil {
			return fmt.Errorf("settle feed configuration parent: %w", err)
		}
		err = dir.Sync()
		closeErr := dir.Close()
		if err != nil || closeErr != nil {
			return fmt.Errorf("settle feed configuration parent: %w", errors.Join(err, closeErr))
		}
		if path == filepath.Dir(path) {
			return nil
		}
	}
}
func withFeedConfiguration(ctx context.Context, operation func(*feedConfigFile) error) error {
	return withClientConfigLock(ctx, true, func(dir *os.File, path string) error {
		contents, err := readClientConfig(dir)
		if errors.Is(err, os.ErrNotExist) {
			contents, err = []byte(`{"version":1,"hosts":[]}`), nil
		}
		if err != nil {
			return err
		}
		value, err := validatedFeedConfig(contents, path)
		if err != nil {
			return &configurationDocumentError{cause: err}
		}
		return operation(&feedConfigFile{dir, path, contents, value})
	})
}

type configurationDocumentError struct{ cause error }

func (e *configurationDocumentError) Error() string {
	return "recipient hosts.json is invalid; inspect this file locally before configuration delivery"
}
func (e *configurationDocumentError) Unwrap() error { return e.cause }

type domainConfigFile struct {
	file  *domainpolicy.DomainFile
	gate  *domainpolicy.CatalogGate
	hosts []string
}

func (f *domainConfigFile) Value() localDomainValue {
	return localDomainValue{Present: f.file.Present, Policy: f.file.Policy}
}
func (f *domainConfigFile) Prepare(digest string) (domainpolicy.CatalogToken, error) {
	if err := f.gate.Prepare(digest, f.hosts); err != nil {
		return domainpolicy.CatalogToken{}, fmt.Errorf("prepare domain generation: %w", err)
	}
	return f.gate.Policy.CatalogToken, nil
}
func (f *domainConfigFile) Save(value localDomainValue) error {
	if err := f.file.Save(value.Policy); err != nil {
		return fmt.Errorf("save selected domain policy: %w", err)
	}
	return nil
}
func (f *domainConfigFile) Settle() error {
	if err := f.file.Settle(); err != nil {
		return fmt.Errorf("settle domain policy: %w", err)
	}
	return nil
}
func withDomainConfiguration(ctx context.Context, operation func(*domainConfigFile) error) error {
	state, err := paths.StateDirPath()
	if err != nil {
		return fmt.Errorf("locate domain generation state: %w", err)
	}
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	hosts, err := LoadHosts()
	if err != nil {
		return err
	}
	ids := make([]string, len(hosts))
	for i, host := range hosts {
		ids[i] = host.ID
	}
	err = domainpolicy.WithCatalogGate(ctx, state, func(gate *domainpolicy.CatalogGate) error {
		return domainpolicy.WithDomainFile(ctx, filepath.Join(filepath.Dir(path), "domains.json"), func(file *domainpolicy.DomainFile) error {
			return operation(&domainConfigFile{file: file, gate: gate, hosts: ids})
		})
	})
	if err != nil {
		return fmt.Errorf("domain configuration: %w", err)
	}
	return nil
}
