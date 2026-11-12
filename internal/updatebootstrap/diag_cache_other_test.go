//go:build !darwin

package updatebootstrap

import "testing"

func diagControlCache(t *testing.T) {
	t.Logf("DIAG CONTROL uncached-96MiB not run on this platform")
}
