package cli

import (
	"context"
	"os"
	"time"
)

type attachmentFileOutput struct {
	file     *os.File
	ctx      context.Context
	fd       int
	pollFD   int32
	cancelFD int32
}

func (o *attachmentFileOutput) Write(payload []byte) (int, error) {
	return o.write(payload, time.Time{})
}

func (o *attachmentFileOutput) restore(sequence string) {
	// A canceled attachment still has to hand the terminal back in order.
	uncanceled := *o
	uncanceled.ctx = context.WithoutCancel(o.ctx)
	uncanceled.cancelFD = -1 // poll skips negative descriptors
	// Platforms with cancellable output also bound these courtesy escapes.
	_, _ = uncanceled.write([]byte(sequence), time.Now().Add(100*time.Millisecond))
}
