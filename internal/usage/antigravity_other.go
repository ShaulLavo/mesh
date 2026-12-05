//go:build !linux

package usage

import (
	"context"
	"errors"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

var errAntigravityUnsupported = errors.New("Antigravity usage collection requires a Linux collector")

func readAntigravity(context.Context, string, func(launchIdentity) error) ([]protocol.UsageAccount, error) {
	return nil, errAntigravityUnsupported
}

func antigravityProcessGone(int, uint64) (bool, error) {
	return false, errAntigravityUnsupported
}

func antigravityBootElapsed() (time.Duration, error) {
	return 0, errAntigravityUnsupported
}
