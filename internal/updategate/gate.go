// Package updategate prevents new workers from entering an uncommitted installation.
package updategate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var ErrUpdating = errors.New("Mesh update is validating; retry session creation shortly")

type UpdatingError struct{ Operation string }

func (e *UpdatingError) Error() string {
	return fmt.Sprintf("%s (operation %s)", ErrUpdating, e.Operation)
}
func (e *UpdatingError) Unwrap() error { return ErrUpdating }

func Path(stateDir string) string { return filepath.Join(stateDir, "update", "activation.gate") }

func Check(stateDir string) error {
	data, err := os.ReadFile(Path(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read update creation gate: %w", err)
	}
	return &UpdatingError{Operation: strings.TrimSpace(string(data))}
}
