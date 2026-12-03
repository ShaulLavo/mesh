//go:build !linux && !darwin

package worker

import "os"

// pipePending cannot ask this platform, so the drain owes only what the reader
// already took.
func pipePending(*os.File) int { return 0 }
