package execution

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/shaul/mesh/internal/session"
)

func seedListReceipts(tb testing.TB, root string, count int) (ListQuery, Key) {
	tb.Helper()
	at := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	intent := Intent{Kind: KindPipe, Command: []string{"/bin/true"}, Cwd: "/tmp", Stdin: StdinClosed}
	query := ListQuery{Host: "list-host", Class: "device", Principal: "matching", Limit: 1, IncludeEnded: true}
	var first Key
	for i := range count {
		principal := "other"
		if i >= count-2 {
			principal = query.Principal
		}
		key := Key{Host: query.Host, Class: query.Class, Principal: principal, Opaque: fmt.Sprintf("job-%d", i)}
		ref := session.Reservation{ID: "7K3A", Instance: fmt.Sprintf("%032x", i+1), BootID: "boot-1", Purpose: PurposeForKind(KindPipe)}
		binding := NewBinding(key, intent, ref, nil)
		r := Receipt{Binding: binding, Key: key, IntentDigest: digest(intent), Owner: "owner-1", Phase: phaseReserved, Acceptance: string(Durable), Publication: pending, LaunchOutcome: notStarted, AcceptedAt: at.Add(time.Duration(i) * time.Millisecond), Removal: removalPresent, Cwd: intent.Cwd}
		if err := r.validate(); err != nil {
			tb.Fatal(err)
		}
		raw, err := json.Marshal(r)
		if err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, requestName(binding.RequestHash)), raw, 0600); err != nil {
			tb.Fatal(err)
		}
		first = key
	}
	return query, first
}

func BenchmarkJournalListPage(b *testing.B) {
	root := b.TempDir()
	j, err := Open(root, "boot-1", "owner-1")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = j.Close() })
	query, first := seedListReceipts(b, root, 9998)
	page, err := j.ListPage(b.Context(), query, nil)
	if err != nil || len(page.Receipts) != 1 || page.Receipts[0].Key != first || page.NextCursor == nil {
		b.Fatalf("warm list len=%d next=%v: %v", len(page.Receipts), page.NextCursor, err)
	}
	benchmarkListWork(b, j, func() {
		page, err := j.ListPage(b.Context(), query, nil)
		if err != nil || len(page.Receipts) != 1 || page.Receipts[0].Key != first || page.NextCursor == nil {
			b.Fatalf("list len=%d next=%v: %v", len(page.Receipts), page.NextCursor, err)
		}
	})
}

func BenchmarkJournalListKeyedAdmission(b *testing.B) {
	root := b.TempDir()
	j, err := Open(root, "boot-1", "owner-1")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = j.Close() })
	query, key := seedListReceipts(b, root, 9998)
	receipt, err := j.readRecord(key.Hash())
	if err != nil {
		b.Fatal(err)
	}
	if err := j.prepareAttempt(receipt.Binding, acceptHooks{}); err != nil {
		b.Fatal(err)
	}
	if _, err := j.ListPage(b.Context(), query, nil); err != nil {
		b.Fatal(err)
	}
	intent := Intent{Kind: KindPipe, Command: []string{"/bin/true"}, Cwd: "/tmp", Stdin: StdinClosed}
	reserve := func() (Binding, error) {
		return Binding{}, fmt.Errorf("replay attempted another reservation")
	}
	b.Run("replay", func(b *testing.B) {
		benchmarkListWork(b, j, func() {
			if _, elected, err := j.Reserve(b.Context(), key, intent, reserve); !errors.Is(err, ErrProgress) || elected {
				b.Fatalf("replay: elected=%v err=%v", elected, err)
			}
		})
	})
	b.Run("write", func(b *testing.B) {
		benchmarkListWork(b, j, func() {
			if err := j.MarkKill(b.Context(), receipt.Binding); err != nil {
				b.Fatal(err)
			}
		})
	})
}

func benchmarkListWork(b *testing.B, j *Journal, work func()) {
	var dirs, data int
	j.files.observe = func(step string) {
		switch step {
		case "directory_sync":
			dirs++
		case "data_sync":
			data++
		}
	}
	elapsed := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		work()
		elapsed = append(elapsed, time.Since(start))
	}
	b.StopTimer()
	j.files.observe = nil
	slices.Sort(elapsed)
	b.ReportMetric(float64(elapsed[(len(elapsed)-1)*50/100].Nanoseconds()), "p50-ns")
	b.ReportMetric(float64(elapsed[(len(elapsed)-1)*95/100].Nanoseconds()), "p95-ns")
	b.ReportMetric(float64(dirs)/float64(b.N), "dir-syncs/op")
	b.ReportMetric(float64(data)/float64(b.N), "data-syncs/op")
}
