// Package hashing computes content fingerprints for files.
package hashing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"

	"lukechampine.com/blake3"

	"github.com/vinaysinghts/doppel/internal/scan"
)

// bufSize is the read buffer for hashing. 1 MiB keeps syscall count low
// without holding much memory per worker.
const bufSize = 1 << 20

// Algorithm names a content hash. It is part of the output format: hashes from
// different algorithms must never be compared (ADR 0006).
type Algorithm string

const (
	SHA256 Algorithm = "sha256" // default; hardware-accelerated on most CPUs
	BLAKE3 Algorithm = "blake3" // fast in software, mainly on x86 in Go today
)

// Hasher fingerprints files with one Algorithm, reusing one read buffer and one hash
// state across calls. Week 1 allocated a fresh 1 MiB buffer per file (1.08 GB
// allocated to hash 64 MB); reuse removes that garbage.
//
// A Hasher is NOT safe for concurrent use: give each goroutine its own.
type Hasher struct {
	buf []byte
	h   hash.Hash

	// afterRead, if set, runs after the last read and before the final
	// check. Tests use it to modify a file mid-hash deterministically.
	afterRead func()
}

// NewHash returns a fresh hash.Hash for algo. Chunking uses it to fingerprint
// chunks with the same algorithms as whole files.
func NewHash(algo Algorithm) (hash.Hash, error) {
	switch algo {
	case SHA256:
		return sha256.New(), nil
	case BLAKE3:
		return blake3.New(32, nil), nil // 32-byte digest, unkeyed: same size as SHA-256
	default:
		return nil, fmt.Errorf("unknown hash algorithm %q (want %s or %s)", algo, SHA256, BLAKE3)
	}
}

// New returns a Hasher for algo with its own reusable buffer.
//
// Every algorithm is plugged in through Go's standard hash.Hash interface, so
// buffer reuse, change detection and cancellation in File are shared by all of
// them; adding an algorithm is one case here.
func New(algo Algorithm) (*Hasher, error) {
	h, err := NewHash(algo)
	if err != nil {
		return nil, err
	}
	return &Hasher{buf: make([]byte, bufSize), h: h}, nil
}

// NewHasher returns a SHA-256 Hasher.
func NewHasher() *Hasher {
	h, _ := New(SHA256) // SHA256 is always valid
	return h
}

// File returns the hex digest of f's contents and the bytes read.
//
// It returns an error wrapping scan.ErrChanged if the file changed:
//   - between the walk and opening it (open-time state != f.State), or
//   - while it was being read (state after reading != state at open, or the
//     bytes read != the size at open).
//
// Both checks use the open file handle (fstat), not the path, so a file
// renamed or replaced mid-read is caught too.
//
// It checks ctx between reads, so cancelling stops even a multi-GB file
// within one buffer's worth of I/O.
func (x *Hasher) File(ctx context.Context, f scan.File) (string, int64, error) {
	file, err := scan.OpenStable(f)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()

	sum, total, err := x.Reader(ctx, file)
	if err == nil {
		if x.afterRead != nil {
			x.afterRead()
		}
		err = file.Check(total)
	} else if ctx.Err() == nil {
		err = fmt.Errorf("hash %s: %w", f.Path, err)
	}
	if err != nil {
		return "", total, err
	}
	return sum, total, nil
}

// Reader returns the hex digest of everything in r and its length. It checks
// ctx between reads.
func (x *Hasher) Reader(ctx context.Context, r io.Reader) (string, int64, error) {
	x.h.Reset()
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", total, err
		}
		n, err := r.Read(x.buf)
		x.h.Write(x.buf[:n]) // hash.Hash.Write never returns an error
		total += int64(n)
		if err == io.EOF {
			return hex.EncodeToString(x.h.Sum(nil)), total, nil
		}
		if err != nil {
			return "", total, err
		}
	}
}
