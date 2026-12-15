package chunk

import (
	"bytes"
	"crypto/sha256"
	"io"
	"math/rand/v2"
	"testing"
	"testing/iotest"
)

// small params keep test inputs small while still producing hundreds of chunks.
var small = Params{Min: 2 << 10, Avg: 8 << 10, Max: 64 << 10}

// randBytes returns n deterministic pseudo-random bytes for seed.
func randBytes(seed byte, n int) []byte {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{seed}).Read(b)
	return b
}

type piece struct {
	off  int64
	size int
	sum  [32]byte
}

// split runs s over r and records every chunk. Chunk.Data is only valid during
// the callback, so it is hashed there, never kept.
func split(t testing.TB, s *Splitter, r io.Reader) []piece {
	t.Helper()
	var out []piece
	if _, err := s.Split(r, func(c Chunk) error {
		out = append(out, piece{c.Offset, len(c.Data), sha256.Sum256(c.Data)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustCDC(t testing.TB, p Params) *Splitter {
	t.Helper()
	s, err := NewFastCDC(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustFixed(t testing.TB, size int) *Splitter {
	t.Helper()
	s, err := NewFixed(size)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSplitCoversInputExactly(t *testing.T) {
	sizes := []int{0, 1, small.Min - 1, small.Min, small.Max, small.Max + 1, 3 << 20}
	for _, n := range sizes {
		data := randBytes(1, n)
		for name, s := range map[string]*Splitter{"fastcdc": mustCDC(t, small), "fixed": mustFixed(t, small.Avg)} {
			var got []byte
			var next int64
			total, err := s.Split(bytes.NewReader(data), func(c Chunk) error {
				if c.Offset != next {
					t.Fatalf("%s n=%d: chunk at %d, want %d (gap or overlap)", name, n, c.Offset, next)
				}
				next += int64(len(c.Data))
				got = append(got, c.Data...)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if total != int64(n) || !bytes.Equal(got, data) {
				t.Fatalf("%s n=%d: chunks don't reassemble the input (total %d)", name, n, total)
			}
		}
	}
}

func TestCDCChunkSizesWithinBounds(t *testing.T) {
	pieces := split(t, mustCDC(t, small), bytes.NewReader(randBytes(2, 8<<20)))
	var sum int
	for i, p := range pieces {
		last := i == len(pieces)-1
		if p.size > small.Max || (!last && p.size < small.Min) {
			t.Fatalf("chunk %d: size %d outside [%d, %d]", i, p.size, small.Min, small.Max)
		}
		sum += p.size
	}
	avg := sum / len(pieces)
	t.Logf("%d chunks, average %d bytes (target %d)", len(pieces), avg, small.Avg)
	// Normalized chunking should land near the target, not at min or max.
	if avg < small.Avg/2 || avg > small.Avg*2 {
		t.Errorf("average chunk %d, want within 2x of %d", avg, small.Avg)
	}
}

// Boundaries must depend on the bytes alone, not on how the reader delivers
// them (a network stream returns short reads; a file returns full ones).
func TestSplitIgnoresReadSizes(t *testing.T) {
	data := randBytes(3, 2<<20)
	want := split(t, mustCDC(t, small), bytes.NewReader(data))
	for name, r := range map[string]io.Reader{
		"one byte at a time": iotest.OneByteReader(bytes.NewReader(data)),
		"half reads":         iotest.HalfReader(bytes.NewReader(data)),
		"data with EOF":      iotest.DataErrReader(bytes.NewReader(data)),
	} {
		got := split(t, mustCDC(t, small), r)
		if len(got) != len(want) {
			t.Fatalf("%s: %d chunks, want %d", name, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: chunk %d differs", name, i)
			}
		}
	}
}

// reused returns the fraction of chunks in b whose content also appears in a.
func reused(a, b []piece) float64 {
	seen := make(map[[32]byte]bool, len(a))
	for _, p := range a {
		seen[p.sum] = true
	}
	n := 0
	for _, p := range b {
		if seen[p.sum] {
			n++
		}
	}
	return float64(n) / float64(len(b))
}

// TestInsertOneByte is the core argument for content-defined chunking: after
// a 1-byte insert, fixed-size chunks all change, CDC chunks re-align.
func TestInsertOneByte(t *testing.T) {
	orig := randBytes(4, 4<<20)
	for _, tc := range []struct {
		name string
		at   int
	}{{"at start", 0}, {"in the middle", len(orig) / 2}} {
		t.Run(tc.name, func(t *testing.T) {
			edited := append(append(append([]byte{}, orig[:tc.at]...), 'X'), orig[tc.at:]...)

			cdcA := split(t, mustCDC(t, small), bytes.NewReader(orig))
			cdcB := split(t, mustCDC(t, small), bytes.NewReader(edited))
			fixA := split(t, mustFixed(t, small.Avg), bytes.NewReader(orig))
			fixB := split(t, mustFixed(t, small.Avg), bytes.NewReader(edited))

			cdc, fix := reused(cdcA, cdcB), reused(fixA, fixB)
			t.Logf("chunks reused after 1-byte insert %s: FastCDC %.1f%% (%d chunks), fixed %.1f%% (%d chunks)",
				tc.name, 100*cdc, len(cdcB), 100*fix, len(fixB))

			if cdc < 0.98 {
				t.Errorf("FastCDC reused %.1f%%, want >= 98%%: boundaries failed to re-align", 100*cdc)
			}
			// Fixed chunks before the insert survive; every one after it is lost.
			wantFix := float64(tc.at/small.Avg) / float64(len(fixB))
			if fix > wantFix+0.01 {
				t.Errorf("fixed reused %.1f%%, expected about %.1f%%", 100*fix, 100*wantFix)
			}
		})
	}
}

func TestParamsValidate(t *testing.T) {
	bad := []Params{
		{Min: 32, Avg: 8 << 10, Max: 64 << 10},       // min below Gear window
		{Min: 8 << 10, Avg: 8 << 10, Max: 64 << 10},  // min == avg
		{Min: 2 << 10, Avg: 10_000, Max: 64 << 10},   // avg not a power of two
		{Min: 2 << 10, Avg: 64 << 10, Max: 64 << 10}, // avg == max
	}
	for _, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("Validate(%+v) = nil, want error", p)
		}
	}
	if err := DefaultParams.Validate(); err != nil {
		t.Errorf("DefaultParams invalid: %v", err)
	}
}

// TestEmitErrorStopsSplit: returning an error (e.g. ctx.Err()) from emit stops
// the split and is passed back unchanged.
func TestEmitErrorStopsSplit(t *testing.T) {
	stop := io.ErrClosedPipe
	calls := 0
	_, err := mustCDC(t, small).Split(bytes.NewReader(randBytes(5, 1<<20)), func(Chunk) error {
		calls++
		return stop
	})
	if err != stop || calls != 1 {
		t.Fatalf("err = %v after %d calls, want %v after 1", err, calls, stop)
	}
}

func BenchmarkSplit(b *testing.B) {
	data := randBytes(6, 32<<20)
	for name, s := range map[string]*Splitter{"fastcdc": mustCDC(b, DefaultParams), "fixed": mustFixed(b, DefaultParams.Avg)} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := s.Split(bytes.NewReader(data), func(Chunk) error { return nil }); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
