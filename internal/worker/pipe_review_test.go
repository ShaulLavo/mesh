package worker

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/session/execution"
)

func newReviewPipeInput(t *testing.T, limit int) (*pipeInput, *os.File, execution.Binding, *execution.Output) {
	t.Helper()
	root := t.TempDir()
	j, err := execution.Open(root, BootID(), "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	key := execution.Key{Host: "host", Class: "local-account", Principal: "account", Opaque: "job"}
	i, err := execution.Normalize(execution.Intent{Kind: execution.KindPipe, Stdin: execution.StdinOpen, Cwd: root, Command: []string{"/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	b := claimReviewPipeInput(t, root, j, key, i)
	a, err := execution.StartAttempt(t.Context(), root, b, i, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if err := a.PrepareInput(); err != nil {
		t.Fatal(err)
	}
	reads, writes, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reads.Close() })
	p := newPipeInput(writes, a, session.MaxInputBytes)
	t.Cleanup(p.stop)
	p.receiptLimit = limit
	out, err := execution.OpenOutput(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	return p, reads, b, out
}

func claimReviewPipeInput(t *testing.T, root string, j *execution.Journal, key execution.Key, i execution.Intent) execution.Binding {
	t.Helper()
	r, created, err := j.Reserve(t.Context(), key, i, func() (execution.Binding, error) {
		ref, err := Reserve(filepath.Join(root, "s"), execution.PurposeForKind(i.Kind))
		return execution.NewBinding(key, i, ref, nil), err
	})
	if err != nil || !created {
		t.Fatalf("reserve pipe input fixture: %v", err)
	}
	if err := j.Dispatch(t.Context(), r.Binding, i); err != nil {
		t.Fatal(err)
	}
	return r.Binding
}

func TestPipeInputFullReceiptBudgetStillAcceptsEOF(t *testing.T) {
	p, child, b, output := newReviewPipeInput(t, 1)
	data := []byte("A")
	admitReviewWrite(t, p, session.InputReceipt{WriteKey: "bytes", Offset: 0, Length: 1}, data)
	extra := session.InputReceipt{WriteKey: "extra", Offset: 1, Length: 1}
	if _, err := p.admit(extra, data); !errors.Is(err, execution.ErrInputLimit) {
		t.Fatalf("full receipt budget: %v", err)
	}
	eof := session.InputReceipt{WriteKey: "eof", Offset: 1, Closed: true}
	admitReviewWrite(t, p, eof, nil)
	admitReviewWrite(t, p, eof, nil)
	saved, err := output.Input(b, "eof", &eof, nil)
	if err != nil || *saved != eof {
		t.Fatalf("lost EOF receipt: %+v %v", saved, err)
	}
	_ = child.SetReadDeadline(time.Now().Add(10 * time.Second))
	got, err := io.ReadAll(child)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("expected exactly one byte followed by EOF: %q %v", got, err)
	}
}

func admitReviewWrite(t *testing.T, p *pipeInput, intent session.InputReceipt, data []byte) {
	t.Helper()
	receipt, err := p.admit(intent, data)
	if err != nil || receipt == nil || *receipt != intent {
		t.Fatalf("unexpected write receipt: %+v %v", receipt, err)
	}
}
