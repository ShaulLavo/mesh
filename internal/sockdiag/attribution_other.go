//go:build !linux && !darwin

package sockdiag

import "context"

func attributedListeners(context.Context, int, func() ([]int, error)) ([]AttributedListener, error) {
	return nil, ErrIncompleteObservation
}
