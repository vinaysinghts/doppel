package scan

import (
	"fmt"
	"os"
)

// Stable is a file opened for reading together with its state at open time.
// It packages the optimistic-concurrency checks from ADR 0005 so every reader
// (whole-file hashing, chunking) applies them the same way:
//
//	s, err := OpenStable(f)   // fails with ErrChanged if f changed since the walk
//	defer s.Close()
//	... read everything from s ...
//	err = s.Check(bytesRead)  // fails with ErrChanged if it changed while reading
//
// Both checks use fstat on the open handle, not the path, so a file renamed
// or replaced mid-read is caught too.
type Stable struct {
	*os.File
	atOpen State
}

// OpenStable opens f.Path and verifies it still matches f.State (when known).
func OpenStable(f File) (*Stable, error) {
	file, err := os.Open(f.Path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	s := &Stable{File: file, atOpen: StateOf(info)}
	if f.State.Known() && !s.atOpen.Same(f.State) {
		file.Close()
		return nil, fmt.Errorf("before reading: %w", ErrChanged)
	}
	return s, nil
}

// Size is the file's size when it was opened.
func (s *Stable) Size() int64 { return s.atOpen.Size }

// Check verifies, after reading, that exactly Size() bytes were read and the
// file's state hasn't changed since it was opened.
func (s *Stable) Check(read int64) error {
	info, err := s.Stat()
	if err != nil {
		return err
	}
	if read != s.atOpen.Size || !StateOf(info).Same(s.atOpen) {
		return fmt.Errorf("while reading: %w", ErrChanged)
	}
	return nil
}
