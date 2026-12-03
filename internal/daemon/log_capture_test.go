package daemon

import (
	"bytes"
	"log"
	"sync"
	"testing"
)

// logCapture is the process logger's sink during a test. Servers, relays and
// workers log from their own goroutines, so every write and read takes the
// same lock.
type logCapture struct {
	mu     sync.Mutex
	output bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.output.Write(p) //nolint:wrapcheck // the logger receives the sink's own result
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.output.String()
}

// captureLogs must run before a test starts the goroutines that log, so their
// cleanups run before the logger is restored.
func captureLogs(t *testing.T) *logCapture {
	t.Helper()
	capture := &logCapture{}
	previous := log.Writer()
	log.SetOutput(capture)
	t.Cleanup(func() { log.SetOutput(previous) })
	return capture
}
