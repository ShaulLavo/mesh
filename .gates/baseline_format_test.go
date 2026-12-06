package main

import (
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/standards/go/baseline"
)

func TestCommittedBaselineValidatesAgainstSharedSchema(t *testing.T) {
	path := filepath.Join("..", ".baselines", "gates.json")
	entries, err := readBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("expected non-empty committed baseline")
	}
	data := []byte(bytesAt(t, path))
	records := make([]baseline.ScanRecord, 0, len(entries))
	for _, key := range sortedKeys(entries) {
		records = append(records, baseline.ScanRecord{Key: key.CanonicalKey(), Measure: entries[key].Allowance})
	}
	scan, diags := baseline.ValidateScan(baseline.ScanResult{Inputs: 1, Coverage: baseline.CoverageFull, Records: records})
	if len(diags) != 0 {
		t.Fatalf("unexpected scan diagnostics: %v", diags)
	}
	if cmp := baseline.Compare(scan, data, data); cmp.Verdict != "pass" {
		t.Fatalf("committed baseline failed shared schema comparison: %+v", cmp)
	}
}

func TestStaleRemovalPreservesRemainingEntriesAndMetadata(t *testing.T) {
	first := sampleEntry(1)
	second := sampleEntry(1)
	second.File = "second.go"
	second.Key = second.CanonicalKey()
	entries := map[findingKey]entry{
		first.findingKey:  first,
		second.findingKey: second,
	}
	path := filepath.Join(t.TempDir(), "gates.json")
	if err := writeBaseline(path, entries); err != nil {
		t.Fatal(err)
	}
	before := []byte(bytesAt(t, path))
	scan, diags := baseline.ValidateScan(baseline.ScanResult{
		Inputs:   1,
		Coverage: baseline.CoverageFull,
		Records:  []baseline.ScanRecord{{Key: second.Key, Measure: 1}},
	})
	if len(diags) != 0 {
		t.Fatalf("unexpected scan diagnostics: %v", diags)
	}
	if err := shrinkBaselineFile(path, before, scan, before); err != nil {
		t.Fatal(err)
	}
	after, err := readBaseline(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 {
		t.Fatalf("after shrink len = %d, want 1", len(after))
	}
	kept, ok := after[second.findingKey]
	if !ok || kept.Reason != second.Reason || kept.Allowance != 1 {
		t.Fatalf("kept entry mutated: %+v", kept)
	}
}
