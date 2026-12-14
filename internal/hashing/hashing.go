// Package hashing computes content fingerprints for files.
package hashing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
)

// bufSize is the read buffer for hashing. 1 MiB keeps syscall count low
// without holding much memory per worker.
const bufSize = 1 << 20

// Hasher fingerprints files with SHA-256, reusing one read buffer and one hash
// state across calls. Week 1 allocated a fresh 1 MiB buffer per file (1.08 GB
// allocated to hash 64 MB); reuse removes that garbage.
//
// A Hasher is NOT safe for concurrent use: give each goroutine its own.
type Hasher struct {
	buf []byte
	h   hash.Hash
}

// NewHasher returns a Hasher with its own buffer.
func NewHasher() *Hasher {
	return &Hasher{buf: make([]byte, bufSize), h: sha256.New()}
}

// File returns the hex SHA-256 of the file's contents and the bytes read.
// It checks ctx between reads, so cancelling stops even a multi-GB file
// within one buffer's worth of I/O instead of after the whole file.
func (x *Hasher) File(ctx context.Context, path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	x.h.Reset()
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", total, err
		}
		n, err := f.Read(x.buf)
		if n > 0 {
			x.h.Write(x.buf[:n]) // hash.Hash.Write never returns an error
			total += int64(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", total, fmt.Errorf("hash %s: %w", path, err)
		}
	}
	return hex.EncodeToString(x.h.Sum(nil)), total, nil
}
