package chunk

import (
	"bytes"
	"testing"
)

// TestGolden freezes the chunk format. Stored chunks are found again only if
// the same bytes are cut at the same places, so the Gear table, the masks and
// DefaultParams must never change silently.
//
// If this test fails after an intentional change, every existing store needs
// re-chunking: write a new ADR before updating these values.
func TestGolden(t *testing.T) {
	var x uint64
	for _, v := range gear {
		x ^= v
	}
	if gear[0] != 0x90e20e6337197dee || gear[255] != 0x5f2b49820c3443d0 || x != 0x556c3339a6dfc7cd {
		t.Fatalf("Gear table changed: gear[0]=%#x gear[255]=%#x xor=%#x", gear[0], gear[255], x)
	}

	want := []int{
		75242, 72054, 68990, 129633, 46056, 93937, 83319, 32355, 65992,
		90261, 90573, 71262, 109096, 144383, 22100, 79939, 67883, 67813,
		71162, 90799, 71169, 65592, 63670, 83965, 112547, 67950, 59410,
	}
	got := split(t, mustCDC(t, DefaultParams), bytes.NewReader(randBytes(7, 2<<20)))
	if len(got) != len(want) {
		t.Fatalf("%d chunks, want %d: chunk boundaries changed", len(got), len(want))
	}
	for i, p := range got {
		if p.size != want[i] {
			t.Fatalf("chunk %d is %d bytes, want %d: chunk boundaries changed", i, p.size, want[i])
		}
	}
}
