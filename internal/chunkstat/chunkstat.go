// Package chunkstat measures how much space deduplication would save, at two
// levels in one pass over each file:
//
//   - whole-file: identical files stored once (what dupfind finds);
//   - chunk-level: identical chunks stored once, with fixed-size or FastCDC
//     chunks (what the Release 2 storage engine will do).
//
// Nothing is written anywhere: this is the "should we build it?" measurement.
package chunkstat

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"sort"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/pool"
	"github.com/vinaysinghts/doppel/internal/scan"
)

// Mode selects the chunking strategy.
type Mode string

const (
	FastCDC Mode = "fastcdc"
	Fixed   Mode = "fixed" // fixed chunks of Params.Avg bytes
)

// Options controls Measure.
type Options struct {
	Mode    Mode
	Params  chunk.Params // Fixed uses Params.Avg as its chunk size
	Algo    hashing.Algorithm
	Workers int // <= 0 means one per CPU
}

// Digest is a raw 32-byte fingerprint. Raw bytes as map keys use half the
// memory of hex strings, which matters with millions of chunks.
type Digest [32]byte

// ref is one chunk of one file: its fingerprint and size. A file's refs, in
// order, are its manifest: everything needed to rebuild it from stored chunks.
type ref struct {
	sum  Digest
	size uint32
}

// fileResult is what a worker sends back for one file.
type fileResult struct {
	file scan.File
	sum  Digest // fingerprint of the whole file, built from its chunk fingerprints
	refs []ref  // in file order
	n    int64
	err  error
}

// Report is the outcome of Measure. "Stored" means the bytes left after
// deduplication; savings = 1 - stored / total.
type Report struct {
	Files      int   `json:"files"`
	TotalBytes int64 `json:"total_bytes"`

	UniqueFiles     int   `json:"unique_files"`
	FileStoredBytes int64 `json:"file_stored_bytes"`

	Chunks           int   `json:"chunks"`
	UniqueChunks     int   `json:"unique_chunks"`
	ChunkStoredBytes int64 `json:"chunk_stored_bytes"`

	Workers int      `json:"workers"`
	Changed []string `json:"changed_during_scan"`
	Errors  []error  `json:"-"`
}

// FileSavings is the fraction of bytes saved by whole-file dedupe.
func (r Report) FileSavings() float64 { return savings(r.FileStoredBytes, r.TotalBytes) }

// ChunkSavings is the fraction of bytes saved by chunk-level dedupe.
func (r Report) ChunkSavings() float64 { return savings(r.ChunkStoredBytes, r.TotalBytes) }

// AvgChunk is the mean chunk size in bytes.
func (r Report) AvgChunk() int64 {
	if r.Chunks == 0 {
		return 0
	}
	return r.TotalBytes / int64(r.Chunks)
}

func savings(stored, total int64) float64 {
	if total == 0 {
		return 0
	}
	return 1 - float64(stored)/float64(total)
}

// newSplitter builds the Splitter for opts.
func newSplitter(opts Options) (*chunk.Splitter, error) {
	switch opts.Mode {
	case FastCDC:
		return chunk.NewFastCDC(opts.Params)
	case Fixed:
		return chunk.NewFixed(opts.Params.Avg)
	default:
		return nil, fmt.Errorf("unknown mode %q (want %s or %s)", opts.Mode, FastCDC, Fixed)
	}
}

// Validate checks opts before any work starts.
func (opts Options) Validate() error {
	if _, err := newSplitter(opts); err != nil {
		return err
	}
	_, err := hashing.NewHash(opts.Algo)
	return err
}

// Measure chunks and fingerprints every file and reports both levels of dedupe.
// Files that change during the scan are skipped (ADR 0005).
func Measure(ctx context.Context, files []scan.File, opts Options) (Report, error) {
	if err := opts.Validate(); err != nil {
		return Report{}, err
	}
	rep := Report{Workers: pool.Size(opts.Workers)}

	// Per worker: one Splitter (its buffer) and two hashes, reused for every file.
	newWorker := func() func(context.Context, scan.File) fileResult {
		sp, _ := newSplitter(opts)              // validated above
		chunkH, _ := hashing.NewHash(opts.Algo) // fingerprints each chunk
		fileH, _ := hashing.NewHash(opts.Algo)  // fingerprints the chunk list
		return func(ctx context.Context, f scan.File) fileResult {
			return chunkFile(ctx, f, sp, chunkH, fileH)
		}
	}

	// Single writer: only this goroutine touches these maps.
	seenFiles := make(map[Digest]struct{})
	seenChunks := make(map[Digest]struct{})
	collect := func(r fileResult) {
		if errors.Is(r.err, scan.ErrChanged) {
			rep.Changed = append(rep.Changed, r.file.Path)
			return
		}
		if r.err != nil {
			if !errors.Is(r.err, context.Canceled) {
				rep.Errors = append(rep.Errors, fmt.Errorf("%s: %w", r.file.Path, r.err))
			}
			return
		}
		rep.Files++
		rep.TotalBytes += r.n
		if _, dup := seenFiles[r.sum]; !dup {
			seenFiles[r.sum] = struct{}{}
			rep.UniqueFiles++
			rep.FileStoredBytes += r.n
		}
		for _, c := range r.refs {
			rep.Chunks++
			if _, dup := seenChunks[c.sum]; !dup {
				seenChunks[c.sum] = struct{}{}
				rep.UniqueChunks++
				rep.ChunkStoredBytes += int64(c.size)
			}
		}
	}

	err := pool.Run(ctx, files, opts.Workers, newWorker, collect)
	sort.Strings(rep.Changed)
	return rep, err
}

// chunkFile reads f once: splits it, fingerprints each chunk, and derives the
// whole-file fingerprint from the ordered chunk fingerprints.
//
// Hashing the chunk list instead of the raw bytes means each byte is hashed
// once, not twice. Two files with the same bytes split into the same chunks
// (boundaries depend only on content), so they get the same list and the same
// whole-file fingerprint.
func chunkFile(ctx context.Context, f scan.File, sp *chunk.Splitter, chunkH, fileH hash.Hash) fileResult {
	res := fileResult{file: f}
	s, err := scan.OpenStable(f)
	if err != nil {
		res.err = err
		return res
	}
	defer s.Close()

	fileH.Reset()
	res.n, res.err = sp.Split(s, func(c chunk.Chunk) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var r ref
		chunkH.Reset()
		chunkH.Write(c.Data)
		chunkH.Sum(r.sum[:0]) // write the digest straight into the array: no allocation
		r.size = uint32(len(c.Data))
		res.refs = append(res.refs, r)
		fileH.Write(r.sum[:])
		return nil
	})
	if res.err != nil {
		return res
	}
	if err := s.Check(res.n); err != nil {
		res.err = err
		return res
	}
	fileH.Sum(res.sum[:0])
	return res
}
