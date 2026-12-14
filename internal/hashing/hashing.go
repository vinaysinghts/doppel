// Package hashing computes content fingerprints for files.
package hashing

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

// bufSize is the read buffer for hashing. 1 MiB keeps syscall count low
// without holding much memory per file. Week 2: benchmark 64 KiB vs 1 MiB vs 4 MiB.
const bufSize = 1 << 20

// File returns the hex SHA-256 of the file's full contents and the number of bytes read.
func File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, bufSize)
	n, err := io.CopyBuffer(h, f, buf)
	if err != nil {
		return "", n, fmt.Errorf("hash %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
