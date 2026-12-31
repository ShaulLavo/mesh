package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestCaptureSixteenMiBSuffixAndConcurrentReaders(t *testing.T) {
	root, b := captureTestBinding(t)
	files, err := OpenFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = files.Close() }()
	capture := &Capture{store: newStreamStore(files, b, KindPTY)}
	if err := initializeStreams([]*streamStore{capture.store}); err != nil {
		t.Fatal(err)
	}
	readers := make([]*Output, 2)
	for index := range readers {
		readers[index], err = OpenOutput(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = readers[index].Close() })
	}
	initial, err := readers[0].Page(t.Context(), b, "pty", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("qr"), captureSegment/2)
	for index := uint64(0); index < captureSuffix/captureSegment; index++ {
		_, err := capture.commit(captureBatch{data: data, start: index * captureSegment, observed: (index + 1) * captureSegment})
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var group sync.WaitGroup
	failures := make(chan error, 2)
	for _, reader := range readers {
		group.Go(func() { failures <- readWhileWrapping(ctx, reader, b) })
	}
	defer func() { cancel(); group.Wait(); close(failures) }()
	checkFirstWrappedByte(t, capture, readers[0], b)
	end := uint64(captureSuffix + 1)
	for _, chunk := range [][]byte{data[1:], data} {
		next := end + uint64(len(chunk))
		if _, err := capture.commit(captureBatch{data: chunk, start: end, observed: next}); err != nil {
			t.Fatal(err)
		}
		end = next
	}
	final, err := capture.commit(captureBatch{start: end, observed: end, final: true, reason: "eof"})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	group.Wait()
	for range 2 {
		if err := <-failures; err != nil {
			t.Fatal(err)
		}
	}
	if final.Earliest != offsetText(2*captureSegment) || final.End != offsetText(end) || final.Loss != "retention" {
		t.Fatalf("wrong retained suffix: %+v", final)
	}
	expired, err := readers[0].Page(t.Context(), b, "pty", initial.EarliestCursor, 1)
	if !errors.Is(err, ErrCursorExpired) || !expired.Gap || len(expired.Bytes) != 0 {
		t.Fatalf("stale reader silently jumped: %+v %v", expired, err)
	}
	page, err := readers[1].Page(t.Context(), b, "pty", "", MaxPage)
	if err != nil || len(page.Bytes) != MaxPage || !bytes.Equal(page.Bytes, bytes.Repeat([]byte("qr"), MaxPage/2)) {
		t.Fatalf("max page: bytes=%d error=%v", len(page.Bytes), err)
	}
	entries, err := files.Names(streamPath(b, KindPTY, "."))
	if err != nil {
		t.Fatal(err)
	}
	diskBytes := int64(0)
	for _, entry := range entries {
		if !validToken(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		diskBytes += info.Size()
	}
	if diskBytes != captureSuffix {
		t.Fatalf("unbounded or missing segments: %d", diskBytes)
	}
}

func checkFirstWrappedByte(t *testing.T, capture *Capture, reader *Output, b Binding) {
	t.Helper()
	first, err := reader.Page(t.Context(), b, KindPTY, "", 1)
	if err != nil || string(first.Bytes) != "q" || first.Loss != "" {
		t.Fatalf("at the retention limit: bytes=%q loss=%q err=%v", first.Bytes, first.Loss, err)
	}
	summary, err := capture.commit(captureBatch{data: []byte("q"), start: captureSuffix, observed: captureSuffix + 1})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := reader.Page(t.Context(), b, KindPTY, first.NextCursor, 1)
	if err != nil || kept.Gap || string(kept.Bytes) != "r" || summary.Earliest != "1" || summary.Loss != captureRetention {
		t.Fatalf("one byte past the retention limit: %+v bytes=%q err=%v", summary, kept.Bytes, err)
	}
	expired, err := reader.Page(t.Context(), b, KindPTY, first.StartCursor, 1)
	if !errors.Is(err, ErrCursorExpired) || !expired.Gap || len(expired.Bytes) != 0 || expired.EarliestCursor != first.NextCursor {
		t.Fatalf("expected a one-byte gap: %+v %v", expired, err)
	}
}

func readWhileWrapping(ctx context.Context, reader *Output, b Binding) error {
	cursor := ""
	for ctx.Err() == nil {
		page, err := reader.Page(ctx, b, "pty", cursor, DefaultPage)
		if errors.Is(err, context.Canceled) {
			return nil
		}
		if errors.Is(err, ErrCursorExpired) {
			cursor = page.EarliestCursor
			continue
		}
		if err != nil {
			return err
		}
		if len(page.Bytes) > DefaultPage {
			return fmt.Errorf("reader exceeded its independent page bound")
		}
		cursor = page.NextCursor
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Millisecond):
		}
	}
	return nil
}
