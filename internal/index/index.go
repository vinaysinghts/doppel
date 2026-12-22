// Package index maps chunk fingerprints to where the chunk lives in the
// segment log (ADR 0010).
//
// The map is in memory. It is never the only copy of anything: every entry
// can be rebuilt from the log, because each record carries its fingerprint.
// A checkpoint file saves the map plus the log position it covers, so
// reopening replays only the records written after it.
package index

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/vinaysinghts/doppel/internal/segment"
)

// Entry is one fingerprint and its location.
type Entry struct {
	FP  segment.Fingerprint
	Loc segment.Location
}

// Index is a concurrent fingerprint → location map.
type Index struct {
	mu sync.RWMutex
	m  map[segment.Fingerprint]segment.Location
}

// New returns an empty index sized for about n entries.
func New(n int) *Index {
	return &Index{m: make(map[segment.Fingerprint]segment.Location, n)}
}

// Get returns where fp is stored.
func (ix *Index) Get(fp segment.Fingerprint) (segment.Location, bool) {
	ix.mu.RLock()
	loc, ok := ix.m[fp]
	ix.mu.RUnlock()
	return loc, ok
}

// Add records fp at loc unless fp is already present. It returns false if it
// was: the existing location wins, so the first copy written stays the live one
// and later copies are orphans for GC.
func (ix *Index) Add(fp segment.Fingerprint, loc segment.Location) bool {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if _, ok := ix.m[fp]; ok {
		return false
	}
	ix.m[fp] = loc
	return true
}

// Delete removes fp. GC uses it for chunks no snapshot references.
func (ix *Index) Delete(fp segment.Fingerprint) {
	ix.mu.Lock()
	delete(ix.m, fp)
	ix.mu.Unlock()
}

// Replace moves fp from old to new, only if it still points at old (compare
// and swap). GC uses it after copying a live record to a new segment.
func (ix *Index) Replace(fp segment.Fingerprint, old, new segment.Location) bool {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if cur, ok := ix.m[fp]; !ok || cur != old {
		return false
	}
	ix.m[fp] = new
	return true
}

// Len is the number of entries.
func (ix *Index) Len() int {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return len(ix.m)
}

// Entries copies the entries out, unsorted.
func (ix *Index) Entries() []Entry {
	ix.mu.RLock()
	out := make([]Entry, 0, len(ix.m))
	for fp, loc := range ix.m {
		out = append(out, Entry{fp, loc})
	}
	ix.mu.RUnlock()
	return out
}

// Checkpoint is a saved index: every entry for records before Covers.
type Checkpoint struct {
	Covers  segment.Position
	Entries []Entry
}

// Checkpoint file layout, little-endian:
//
//	magic "dpix" (4) | version (4) | covers.segment (4) | covers.offset (8) | count (8)
//	count × [ fingerprint (32) | segment (4) | offset (8) | length (4) ]   sorted by fingerprint
//	CRC32C of everything above (4)
//
// Sorted entries make the file deterministic, and are the bulk-load order a
// B+tree will want later.
const (
	ckptMagic   = "dpix"
	ckptVersion = 1
	headerLen   = 4 + 4 + 4 + 8 + 8
	entryLen    = segment.FingerprintSize + 4 + 8 + 4
)

var (
	// ErrNoCheckpoint means there is no checkpoint file: rebuild from the log.
	ErrNoCheckpoint = errors.New("index: no checkpoint")
	// ErrBadCheckpoint means the file exists but can't be trusted: rebuild.
	ErrBadCheckpoint = errors.New("index: checkpoint damaged")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// WriteCheckpoint saves c to path atomically: readers see either the old file
// or the complete new one, never a mix.
//
// The recipe, each step needed:
//  1. write the whole file under a temporary name;
//  2. fsync it, so its bytes are on disk before its name points at them;
//  3. rename it over path (atomic on POSIX filesystems);
//  4. fsync the directory, so the rename itself survives a crash.
func WriteCheckpoint(path string, c Checkpoint) error {
	sort.Slice(c.Entries, func(i, j int) bool {
		return bytes.Compare(c.Entries[i].FP[:], c.Entries[j].FP[:]) < 0
	})
	b := make([]byte, headerLen, headerLen+len(c.Entries)*entryLen+4)
	copy(b, ckptMagic)
	binary.LittleEndian.PutUint32(b[4:], ckptVersion)
	binary.LittleEndian.PutUint32(b[8:], c.Covers.Segment)
	binary.LittleEndian.PutUint64(b[12:], uint64(c.Covers.Offset))
	binary.LittleEndian.PutUint64(b[20:], uint64(len(c.Entries)))
	var e [entryLen]byte
	for _, en := range c.Entries {
		copy(e[:], en.FP[:])
		binary.LittleEndian.PutUint32(e[32:], en.Loc.Segment)
		binary.LittleEndian.PutUint64(e[36:], uint64(en.Loc.Offset))
		binary.LittleEndian.PutUint32(e[44:], en.Loc.Length)
		b = append(b, e[:]...)
	}
	b = binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, castagnoli))

	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// ReadCheckpoint loads and fully verifies a checkpoint.
func ReadCheckpoint(path string) (Checkpoint, error) {
	var c Checkpoint
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, ErrNoCheckpoint
	}
	if err != nil {
		return c, err
	}
	bad := func(why string) (Checkpoint, error) {
		return Checkpoint{}, fmt.Errorf("%w: %s", ErrBadCheckpoint, why)
	}
	if len(b) < headerLen+4 {
		return bad("too short")
	}
	body, sum := b[:len(b)-4], binary.LittleEndian.Uint32(b[len(b)-4:])
	if crc32.Checksum(body, castagnoli) != sum {
		return bad("checksum mismatch")
	}
	if string(body[:4]) != ckptMagic {
		return bad("not a checkpoint file")
	}
	if v := binary.LittleEndian.Uint32(body[4:]); v != ckptVersion {
		return bad(fmt.Sprintf("version %d, want %d", v, ckptVersion))
	}
	c.Covers.Segment = binary.LittleEndian.Uint32(body[8:])
	c.Covers.Offset = int64(binary.LittleEndian.Uint64(body[12:]))
	n := binary.LittleEndian.Uint64(body[20:])
	if uint64(len(body)-headerLen) != n*entryLen {
		return bad("entry count doesn't match file size")
	}
	c.Entries = make([]Entry, n)
	for i := range c.Entries {
		e := body[headerLen+i*entryLen:]
		copy(c.Entries[i].FP[:], e[:32])
		c.Entries[i].Loc = segment.Location{
			Segment: binary.LittleEndian.Uint32(e[32:]),
			Offset:  int64(binary.LittleEndian.Uint64(e[36:])),
			Length:  binary.LittleEndian.Uint32(e[44:]),
		}
		if i > 0 && bytes.Compare(c.Entries[i-1].FP[:], c.Entries[i].FP[:]) >= 0 {
			return bad("entries not sorted and unique")
		}
	}
	return c, nil
}

// FromCheckpoint builds an index holding c's entries.
func FromCheckpoint(c Checkpoint) *Index {
	ix := New(len(c.Entries))
	for _, e := range c.Entries {
		ix.m[e.FP] = e.Loc
	}
	return ix
}

// CheckpointCount reads only the entry count from a checkpoint's header. It
// doesn't verify the file, so it is for display, never for decisions.
func CheckpointCount(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var h [headerLen]byte
	if _, err := io.ReadFull(f, h[:]); err != nil || string(h[:4]) != ckptMagic {
		return 0, ErrBadCheckpoint
	}
	return int64(binary.LittleEndian.Uint64(h[20:])), nil
}
