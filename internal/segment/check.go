package segment

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
)

// checkWindow is how much of a segment CheckSegment reads at a time. Loading
// whole 256 MiB segments would cost 256 MiB per worker.
const checkWindow = 1 << 20

// damagedMu lets one CheckSegment at a time load a whole segment to search
// for the next valid record, so many damaged segments can't exhaust memory.
var damagedMu sync.Mutex

// CheckSegment reads every record of segment id in order and calls fn for
// each. Unlike Scan it does not stop at damage: fn gets the damaged range with
// err set (Length is the bytes skipped, data is nil) and checking resumes at
// the next valid record. It is safe to check several segments at once.
//
// data is only valid during the call. buf is reused if large enough; pass the
// returned buffer to the next call. An error means the file could not be read
// or fn returned one.
func (l *Log) CheckSegment(id uint32, buf []byte, fn func(loc Location, fp Fingerprint, data []byte, err error) error) ([]byte, error) {
	l.mu.Lock()
	f, ok := l.files[id]
	size, active, closed := l.size, id == l.activeID, l.closed
	l.mu.Unlock()
	if closed {
		return buf, ErrClosed
	}
	if !ok {
		return buf, fmt.Errorf("%w: segment %d", ErrBadPosition, id)
	}
	if !active {
		st, err := f.Stat()
		if err != nil {
			return buf, err
		}
		size = st.Size()
	}
	if len(buf) < checkWindow {
		buf = make([]byte, checkWindow)
	}

	// buf[r:w] holds the file's bytes from off on.
	var off int64
	r, w := 0, 0
	need := func(n int) error { // makes buf[r:w] at least n bytes; n fits in the file
		if w-r >= n {
			return nil
		}
		if n > len(buf) {
			bigger := make([]byte, n)
			copy(bigger, buf[r:w])
			buf = bigger
		} else {
			copy(buf, buf[r:w])
		}
		r, w = 0, w-r
		want := int(min(int64(len(buf)-w), size-off-int64(w)))
		if _, err := f.ReadAt(buf[w:w+want], off+int64(w)); err != nil {
			return fmt.Errorf("segment: read %s offset %d: %w", segName(id), off+int64(w), err)
		}
		w += want
		return nil
	}

	for off < size {
		if size-off >= headerSize {
			if err := need(headerSize); err != nil {
				return buf, err
			}
			if n, ok := recordSize(buf[r:w], size-off); ok {
				if err := need(n); err != nil {
					return buf, err
				}
				if fp, data, _, err := decode(buf[r : r+n]); err == nil {
					if err := fn(Location{Segment: id, Offset: off, Length: uint32(len(data))}, fp, data, nil); err != nil {
						return buf, err
					}
					r, off = r+n, off+int64(n)
					continue
				}
			}
		}
		skip, err := nextValid(f, off, size)
		if err != nil {
			return buf, err
		}
		loc := Location{Segment: id, Offset: off, Length: uint32(min(skip, 1<<32-1))}
		if err := fn(loc, Fingerprint{}, nil, fmt.Errorf("%w: %s offset %d, %d bytes", ErrCorrupt, segName(id), off, skip)); err != nil {
			return buf, err
		}
		off += skip
		r, w = 0, 0
	}
	return buf, nil
}

// recordSize reads a header's length field. ok is false if this can't be the
// start of a record that ends within left bytes.
func recordSize(h []byte, left int64) (n int, ok bool) {
	length := binary.LittleEndian.Uint32(h[4:8])
	if binary.LittleEndian.Uint32(h[:4]) != magic || length > MaxRecord || headerSize+int64(length) > left {
		return 0, false
	}
	return headerSize + int(length), true
}

// nextValid returns how many bytes after the damaged record at off the next
// valid one starts, or everything up to size if there is none.
func nextValid(f io.ReaderAt, off, size int64) (int64, error) {
	left := size - off
	valid := func(at int64) (bool, error) {
		if size-at < headerSize {
			return false, nil
		}
		h := make([]byte, headerSize)
		if _, err := f.ReadAt(h, at); err != nil {
			return false, err
		}
		n, ok := recordSize(h, size-at)
		if !ok {
			return false, nil
		}
		b := make([]byte, n)
		if _, err := f.ReadAt(b, at); err != nil {
			return false, err
		}
		_, _, _, err := decode(b)
		return err == nil, nil
	}

	// Usually only data bytes are wrong and the length still leads to the next
	// record. Trying that first also avoids mistaking chunk data for records:
	// a backup of a doppel store holds valid records inside its chunks.
	if left >= headerSize {
		h := make([]byte, headerSize)
		if _, err := f.ReadAt(h, off); err != nil {
			return 0, err
		}
		if n, ok := recordSize(h, left); ok {
			if int64(n) == left {
				return left, nil
			}
			if good, err := valid(off + int64(n)); err != nil || good {
				return int64(n), err
			}
		}
	}

	damagedMu.Lock()
	defer damagedMu.Unlock()
	b := make([]byte, left)
	if _, err := f.ReadAt(b, off); err != nil {
		return 0, err
	}
	mark := binary.LittleEndian.AppendUint32(nil, magic)
	for i := 1; i < len(b); i++ {
		j := bytes.Index(b[i:], mark)
		if j < 0 {
			break
		}
		i += j
		if _, _, _, err := decode(b[i:]); err == nil {
			return int64(i), nil
		}
	}
	return left, nil
}
