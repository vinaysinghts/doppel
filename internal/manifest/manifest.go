// Package manifest records what a backup contains: every file's path,
// metadata and ordered chunk list (ADR 0013).
//
// A manifest is a byte stream, sorted by path. It is not written as a file:
// it is cut into chunks and stored in the store like any file data, so a
// second snapshot of a mostly unchanged folder dedupes its manifest too. A
// small snapshot file (package snapshot) lists the manifest's chunks.
package manifest

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/vinaysinghts/doppel/internal/segment"
)

// Entry is one file in a backup.
type Entry struct {
	Path    string // relative to the backup root, '/'-separated
	Mode    fs.FileMode
	Size    int64
	MTimeNs int64 // modification time, ns since the Unix epoch
	CTimeNs int64 // change time, ns; 0 where the OS has none
	Inode   uint64
	Chunks  []segment.Fingerprint // in file order
}

// Stream layout: magic "dpmf", version byte, then entries:
//
//	uvarint len(path) | path | uvarint mode | uvarint size | varint mtime |
//	varint ctime | uvarint inode | uvarint nchunks | nchunks × 32-byte fingerprint
//
// and a final uvarint 0 path length as the end marker (paths are never empty).
const (
	magic   = "dpmf"
	version = 1
	maxPath = 64 << 10
	// MaxChunks bounds one file's chunk list when decoding (4 KiB min chunk
	// × 2^24 = 64 GiB per file), so a damaged count can't allocate gigabytes.
	MaxChunks = 1 << 24
)

// ErrBad means the stream is not a valid manifest.
var ErrBad = errors.New("manifest: malformed")

// Writer encodes entries. They must arrive sorted by path, without repeats:
// sorted order is what makes an unchanged folder produce an unchanged stream.
type Writer struct {
	w     *bufio.Writer
	last  string
	n     int
	err   error
	vbuf  [binary.MaxVarintLen64]byte
	begun bool
}

// NewWriter starts a manifest stream on w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: bufio.NewWriterSize(w, 64<<10)} }

func (mw *Writer) uvarint(v uint64) {
	n := binary.PutUvarint(mw.vbuf[:], v)
	mw.w.Write(mw.vbuf[:n])
}

func (mw *Writer) varint(v int64) {
	n := binary.PutVarint(mw.vbuf[:], v)
	mw.w.Write(mw.vbuf[:n])
}

// Add appends one entry.
func (mw *Writer) Add(e Entry) error {
	if mw.err != nil {
		return mw.err
	}
	if !mw.begun {
		mw.w.WriteString(magic)
		mw.w.WriteByte(version)
		mw.begun = true
	}
	switch {
	case e.Path == "" || len(e.Path) > maxPath:
		mw.err = fmt.Errorf("manifest: bad path length %d", len(e.Path))
	case mw.n > 0 && e.Path <= mw.last:
		mw.err = fmt.Errorf("manifest: %q after %q: entries must be sorted and unique", e.Path, mw.last)
	}
	if mw.err != nil {
		return mw.err
	}
	mw.uvarint(uint64(len(e.Path)))
	mw.w.WriteString(e.Path)
	mw.uvarint(uint64(e.Mode))
	mw.uvarint(uint64(e.Size))
	mw.varint(e.MTimeNs)
	mw.varint(e.CTimeNs)
	mw.uvarint(e.Inode)
	mw.uvarint(uint64(len(e.Chunks)))
	for i := range e.Chunks {
		mw.w.Write(e.Chunks[i][:])
	}
	mw.last = e.Path
	mw.n++
	return nil
}

// Close writes the end marker and flushes. It returns the entry count.
func (mw *Writer) Close() (int, error) {
	if mw.err != nil {
		return mw.n, mw.err
	}
	if !mw.begun {
		mw.w.WriteString(magic)
		mw.w.WriteByte(version)
	}
	mw.uvarint(0)
	return mw.n, mw.w.Flush()
}

// Reader decodes a manifest stream.
type Reader struct {
	r    *bufio.Reader
	last string
	n    int
	done bool
}

// NewReader checks the header and returns a Reader.
func NewReader(r io.Reader) (*Reader, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var h [5]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return nil, fmt.Errorf("%w: header: %v", ErrBad, err)
	}
	if string(h[:4]) != magic || h[4] != version {
		return nil, fmt.Errorf("%w: not a version %d manifest", ErrBad, version)
	}
	return &Reader{r: br}, nil
}

// Next returns the next entry, or io.EOF after the last one.
func (mr *Reader) Next() (Entry, error) {
	var e Entry
	if mr.done {
		return e, io.EOF
	}
	bad := func(what string, err error) (Entry, error) {
		if err == nil {
			err = errors.New("out of range")
		}
		return Entry{}, fmt.Errorf("%w: entry %d %s: %v", ErrBad, mr.n, what, err)
	}
	plen, err := binary.ReadUvarint(mr.r)
	if err != nil {
		return bad("path length", err)
	}
	if plen == 0 {
		mr.done = true
		return e, io.EOF
	}
	if plen > maxPath {
		return bad("path length", nil)
	}
	p := make([]byte, plen)
	if _, err := io.ReadFull(mr.r, p); err != nil {
		return bad("path", err)
	}
	e.Path = string(p)
	if mr.n > 0 && e.Path <= mr.last {
		return bad("order", fmt.Errorf("%q after %q", e.Path, mr.last))
	}
	mode, err := binary.ReadUvarint(mr.r)
	if err != nil {
		return bad("mode", err)
	}
	size, err := binary.ReadUvarint(mr.r)
	if err != nil || size > 1<<62 {
		return bad("size", err)
	}
	if e.MTimeNs, err = binary.ReadVarint(mr.r); err != nil {
		return bad("mtime", err)
	}
	if e.CTimeNs, err = binary.ReadVarint(mr.r); err != nil {
		return bad("ctime", err)
	}
	if e.Inode, err = binary.ReadUvarint(mr.r); err != nil {
		return bad("inode", err)
	}
	nc, err := binary.ReadUvarint(mr.r)
	if err != nil || nc > MaxChunks {
		return bad("chunk count", err)
	}
	e.Mode, e.Size = fs.FileMode(mode), int64(size)
	e.Chunks = make([]segment.Fingerprint, nc)
	for i := range e.Chunks {
		if _, err := io.ReadFull(mr.r, e.Chunks[i][:]); err != nil {
			return bad("chunk", err)
		}
	}
	mr.last = e.Path
	mr.n++
	return e, nil
}

// ReadAll decodes every entry.
func ReadAll(r io.Reader) ([]Entry, error) {
	mr, err := NewReader(r)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for {
		e, err := mr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
}
