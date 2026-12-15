package chunkstat

import (
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
)

var small = chunk.Params{Min: 2 << 10, Avg: 8 << 10, Max: 64 << 10}

func randBytes(seed byte, n int) []byte {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{seed}).Read(b)
	return b
}

// tree writes three files that share content in the three interesting ways:
//
//	a.bin      1 MiB of random bytes
//	copy.bin   identical to a.bin        → whole-file dedupe catches it
//	edited.bin a.bin with 100 bytes inserted at 300 KiB
//	           → whole-file misses it; fixed chunks keep only the first 300 KiB;
//	             FastCDC keeps nearly all of it
func tree(t *testing.T) []scan.File {
	t.Helper()
	root := t.TempDir()
	a := randBytes(1, 1<<20)
	at := 300 << 10
	edited := append(append(append([]byte{}, a[:at]...), randBytes(2, 100)...), a[at:]...)
	for name, data := range map[string][]byte{"a.bin": a, "copy.bin": a, "edited.bin": edited} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sc, err := scan.Walk(root, scan.Options{MinSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	return sc.Files
}

func measure(t *testing.T, files []scan.File, mode Mode) Report {
	t.Helper()
	rep, err := Measure(context.Background(), files, Options{Mode: mode, Params: small, Algo: hashing.SHA256, Workers: 3})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func TestMeasureRanksTheThreeLevels(t *testing.T) {
	files := tree(t)
	cdc := measure(t, files, FastCDC)
	fix := measure(t, files, Fixed)

	t.Logf("whole-file %.1f%% saved, fixed %.1f%%, FastCDC %.1f%%",
		100*cdc.FileSavings(), 100*fix.ChunkSavings(), 100*cdc.ChunkSavings())

	// Whole-file: only copy.bin dedupes, so about 1/3 saved, identical in both runs.
	if cdc.UniqueFiles != 2 || fix.UniqueFiles != 2 {
		t.Fatalf("unique files = %d / %d, want 2 (copy.bin is the only exact duplicate)", cdc.UniqueFiles, fix.UniqueFiles)
	}
	// FastCDC must beat fixed, which must beat whole-file.
	if !(cdc.ChunkSavings() > fix.ChunkSavings() && fix.ChunkSavings() > fix.FileSavings()) {
		t.Fatalf("want FastCDC > fixed > whole-file savings; got %.3f, %.3f, %.3f",
			cdc.ChunkSavings(), fix.ChunkSavings(), fix.FileSavings())
	}
	// edited.bin is a.bin plus 100 bytes: FastCDC should store close to 1 MiB
	// in total, not 2 MiB.
	if cdc.ChunkStoredBytes > (1<<20)+(100<<10) {
		t.Errorf("FastCDC stored %d bytes, want about 1 MiB", cdc.ChunkStoredBytes)
	}
}

func TestMeasureSameResultAnyWorkerCount(t *testing.T) {
	files := tree(t)
	var first Report
	for i, w := range []int{1, 2, 8} {
		rep, err := Measure(context.Background(), files, Options{Mode: FastCDC, Params: small, Algo: hashing.SHA256, Workers: w})
		if err != nil {
			t.Fatal(err)
		}
		rep.Workers = 0 // the only field allowed to differ
		if i == 0 {
			first = rep
			continue
		}
		if rep.UniqueChunks != first.UniqueChunks || rep.ChunkStoredBytes != first.ChunkStoredBytes || rep.UniqueFiles != first.UniqueFiles {
			t.Fatalf("workers=%d gave %+v, workers=1 gave %+v", w, rep, first)
		}
	}
}

func TestMeasureRejectsBadOptions(t *testing.T) {
	for _, opts := range []Options{
		{Mode: "rabin", Params: small, Algo: hashing.SHA256},
		{Mode: FastCDC, Params: chunk.Params{Min: 1, Avg: 3, Max: 2}, Algo: hashing.SHA256},
		{Mode: FastCDC, Params: small, Algo: "md5"},
	} {
		if _, err := Measure(context.Background(), nil, opts); err == nil {
			t.Errorf("Measure(%+v) = nil error, want error", opts)
		}
	}
}
