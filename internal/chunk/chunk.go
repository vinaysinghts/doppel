// Package chunk splits a byte stream into chunks for deduplication.
//
// Two strategies share one streaming Splitter:
//
//   - Fixed: cut every N bytes. Simple, but inserting one byte shifts every
//     later boundary, so every later chunk changes (the boundary-shift problem).
//   - FastCDC: content-defined chunking. A rolling Gear hash over the bytes
//     decides where to cut, so boundaries follow the content and re-align
//     after an insert or delete. Xia et al., "FastCDC: a Fast and Efficient
//     Content-Defined Chunking Approach for Data Deduplication", USENIX ATC 2016.
//
// Chunk boundaries are part of the storage format: if the algorithm, the Gear
// table or the parameters change, previously stored chunks stop matching.
// TestGolden pins them (ADR 0007).
package chunk

import (
	"errors"
	"fmt"
	"io"
	"math/bits"
)

// Params are FastCDC's size limits in bytes.
type Params struct {
	Min int // no cut before this many bytes (those bytes are not even hashed)
	Avg int // target average; must be a power of two
	Max int // forced cut at this many bytes
}

// DefaultParams suit files on a laptop or a backup store: large enough that
// the per-chunk index stays small, small enough to share partial overlaps.
var DefaultParams = Params{Min: 16 << 10, Avg: 64 << 10, Max: 256 << 10}

// Validate reports whether p can be used.
func (p Params) Validate() error {
	switch {
	case p.Min < 64:
		return fmt.Errorf("min %d: must be at least 64 bytes (the Gear hash window)", p.Min)
	case !(p.Min < p.Avg && p.Avg < p.Max):
		return fmt.Errorf("need min < avg < max, got %d/%d/%d", p.Min, p.Avg, p.Max)
	case p.Avg&(p.Avg-1) != 0:
		return fmt.Errorf("avg %d: must be a power of two", p.Avg)
	case bits.Len(uint(p.Avg))-1 < 8:
		return fmt.Errorf("avg %d: must be at least 256", p.Avg)
	}
	return nil
}

// Chunk is one piece of the stream.
//
// Data aliases the Splitter's internal buffer and is valid only until the
// callback returns: hash it or copy it, never keep the slice. This avoids
// copying every byte a second time.
type Chunk struct {
	Offset int64
	Data   []byte
}

// Splitter cuts a stream into chunks with a reusable buffer. Not safe for
// concurrent use: give each goroutine its own (like hashing.Hasher).
type Splitter struct {
	cut func(window []byte) int // length of the next chunk; window is full unless at EOF
	buf []byte                  // len == max chunk size
}

// NewFastCDC returns a content-defined Splitter.
func NewFastCDC(p Params) (*Splitter, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	c := newCDC(p)
	return &Splitter{cut: c.cut, buf: make([]byte, p.Max)}, nil
}

// NewFixed returns a Splitter that cuts every size bytes.
func NewFixed(size int) (*Splitter, error) {
	if size <= 0 {
		return nil, errors.New("fixed chunk size must be positive")
	}
	return &Splitter{
		cut: func(w []byte) int { return min(len(w), size) },
		buf: make([]byte, size),
	}, nil
}

// Split reads r to the end and calls emit for each chunk, in order. It
// returns the total bytes read. An error from emit stops the split and is
// returned as is (use it for cancellation: return ctx.Err()).
//
// Boundaries depend only on the bytes, never on how r delivers them: the
// window is always refilled to the full max size before cutting, unless the
// stream has ended. TestSplitIgnoresReadSizes checks this.
func (s *Splitter) Split(r io.Reader, emit func(Chunk) error) (int64, error) {
	buf := s.buf
	var (
		offset int64
		end    int // buf[:end] holds unconsumed bytes
		eof    bool
	)
	for {
		if !eof && end < len(buf) {
			n, err := io.ReadFull(r, buf[end:])
			end += n
			switch {
			case err == io.EOF || err == io.ErrUnexpectedEOF:
				eof = true
			case err != nil:
				return offset, err
			}
		}
		if end == 0 {
			return offset, nil
		}
		n := s.cut(buf[:end])
		if err := emit(Chunk{Offset: offset, Data: buf[:n]}); err != nil {
			return offset, err
		}
		offset += int64(n)
		end = copy(buf, buf[n:end]) // keep the tail; it starts the next chunk
	}
}
