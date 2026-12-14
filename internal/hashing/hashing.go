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

	"github.com/vinaysinghts/doppel/internal/scan"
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

	// afterRead, if set, runs after the last read and before the final
	// check. Tests use it to modify a file mid-hash deterministically.
	afterRead func()
}

// NewHasher returns a Hasher with its own buffer.
func NewHasher() *Hasher {
	return &Hasher{buf: make([]byte, bufSize), h: sha256.New()}
}

// File returns the hex SHA-256 of f's contents and the bytes read.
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
	file, err := os.Open(f.Path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return "", 0, err
	}
	atOpen := scan.StateOf(info)
	if f.State.Known() && !atOpen.Same(f.State) {
		return "", 0, fmt.Errorf("before reading: %w", scan.ErrChanged)
	}

	x.h.Reset()
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", total, err
		}
		n, err := file.Read(x.buf)
		if n > 0 {
			x.h.Write(x.buf[:n]) // hash.Hash.Write never returns an error
			total += int64(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", total, fmt.Errorf("hash %s: %w", f.Path, err)
		}
	}

	if x.afterRead != nil {
		x.afterRead()
	}
	info, err = file.Stat()
	if err != nil {
		return "", total, err
	}
	if total != atOpen.Size || !scan.StateOf(info).Same(atOpen) {
		return "", total, fmt.Errorf("while reading: %w", scan.ErrChanged)
	}
	return hex.EncodeToString(x.h.Sum(nil)), total, nil
}
