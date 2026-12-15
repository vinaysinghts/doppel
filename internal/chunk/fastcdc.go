package chunk

import "math/bits"

// gear holds 256 pseudo-random 64-bit values, one per byte value. The rolling
// hash adds gear[b] for each byte b. Generated from a fixed seed, never
// changed: TestGolden fails if it is.
var gear = func() (t [256]uint64) {
	// splitmix64: a tiny, well-known generator; any fixed seed works as long
	// as it never changes.
	x := uint64(0x646f7070656c) // "doppel"
	for i := range t {
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		t[i] = z ^ (z >> 31)
	}
	return t
}()

// cdc is FastCDC with normalized chunking.
type cdc struct {
	min, avg, max int
	maskS, maskL  uint64
}

// Normalization level: maskS has 2 more bits than log2(avg) (cut less likely
// before avg), maskL has 2 fewer (cut more likely after avg). Chunk sizes then
// cluster around avg instead of spreading out exponentially.
const normLevel = 2

func newCDC(p Params) *cdc {
	n := bits.Len(uint(p.Avg)) - 1 // log2(avg)
	return &cdc{
		min:   p.Min,
		avg:   p.Avg,
		max:   p.Max,
		maskS: topBits(n + normLevel),
		maskL: topBits(n - normLevel),
	}
}

// topBits returns a mask of the n most significant bits.
//
// In a Gear hash (h = h<<1 + gear[b]) each new byte shifts older ones left,
// so the HIGH bits mix up to the last 64 bytes while the low bits see only the
// last few. Testing the high bits gives a 64-byte content window. (The paper
// spreads mask bits across the word; using the top bits is a simpler choice
// with the same effect for this hash.)
func topBits(n int) uint64 { return ^uint64(0) << (64 - n) }

// cut returns the length of the next chunk in window. window holds max bytes,
// or fewer only when the stream has ended.
func (c *cdc) cut(window []byte) int {
	n := len(window)
	if n <= c.min {
		return n
	}
	if n > c.max {
		n = c.max
	}
	normal := c.avg
	if n < normal {
		normal = n
	}

	var h uint64
	i := c.min // skip the first min bytes entirely: never cut there, never hash them
	for ; i < normal; i++ {
		h = h<<1 + gear[window[i]]
		if h&c.maskS == 0 { // strict mask: cutting early is unlikely
			return i + 1
		}
	}
	for ; i < n; i++ {
		h = h<<1 + gear[window[i]]
		if h&c.maskL == 0 { // loose mask: once past avg, cut soon
			return i + 1
		}
	}
	return n // no boundary found: forced cut at max (or end of stream)
}
