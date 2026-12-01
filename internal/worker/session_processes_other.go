//go:build !linux && !darwin

package worker

import (
	"fmt"

	"github.com/shaul/mesh/internal/sockdiag"
)

func captureProcessBirth(int) *ProcessBirth { return nil }

func SessionProcesses(id string, _ int) ([]int, error) {
	return nil, fmt.Errorf("session %s: %w", id, sockdiag.ErrIncompleteObservation)
}

func SessionProcessesWithBirth(id string, _ int, _ *ProcessBirth) ([]int, error) {
	return nil, fmt.Errorf("session %s: %w", id, sockdiag.ErrIncompleteObservation)
}
