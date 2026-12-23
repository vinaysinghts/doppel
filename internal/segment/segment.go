// Package segment is doppel's append-only chunk log: the data half of the
// store (ADR 0009).
//
// Chunks are appended to numbered segment files (seg-00000001.log, ...). A
// record is never changed after it is written; when the active segment is
// full a new one is started. The index (a later step) maps fingerprints to
// Locations and is written only after the data it points at is durable.
//
// Durability: Append puts bytes in the OS page cache, which a power cut
// loses. Put returns only after an fsync covers the record. Concurrent Put
// calls share fsyncs (group commit), so 64 writers don't cost 64 fsyncs.
package segment

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/vinaysinghts/doppel/internal/faults"
)

// DefaultMaxSegmentBytes is when a new segment is started.
const DefaultMaxSegmentBytes = 256 << 20

var (
	// ErrClosed is returned by every call after Close.
	ErrClosed = errors.New("segment: log closed")
	// ErrCorrupt means a record failed its checksum somewhere recovery or a
	// read cannot explain as a torn tail.
	ErrCorrupt = errors.New("segment: corrupt record")
)

// Location says where a record lives. The index keeps one per chunk in memory,
// so the 8-byte field comes first: with it in the middle, alignment padding
// makes this 24 bytes instead of 16. The order on disk is separate and fixed
// (package index).
type Location struct {
	Offset  int64  // of the record header within the file
	Segment uint32 // file number
	Length  uint32 // of the data
}

// Options configure a Log.
type Options struct {
	// MaxSegmentBytes starts a new segment when the next record would make the
	// active one bigger than this. 0 means DefaultMaxSegmentBytes.
	MaxSegmentBytes int64
	// Durable says how far the log is known to be on disk: the position saved
	// in the last checkpoint. A bad record before it was once complete, so it is
	// damage. One after it may simply never have been finished. The zero
	// Position means nothing is known.
	Durable Position
	// Strict refuses to open a log with damage in it.
	Strict bool
}

// Damage is a range of bytes in which no valid record could be found. It is
// skipped, never used and never deleted by recovery.
type Damage struct {
	Segment uint32
	Offset  int64
	Length  int64
	// WasDurable is true if the range had been safely written: the disk, or
	// something else, changed it later. If false it may be a write that a power
	// cut stopped, which no finished backup depends on. Reading an older segment
	// reports true, also for a range that an earlier recovery skipped there.
	WasDurable bool
}

// Has reports whether loc's record starts inside d.
func (d Damage) Has(loc Location) bool {
	return loc.Segment == d.Segment && loc.Offset >= d.Offset && loc.Offset < d.Offset+d.Length
}

// Recovery reports what Open found.
type Recovery struct {
	Segments       int      // files found
	TailRecords    int      // valid records in the last segment
	TruncatedBytes int64    // bytes of an unfinished write cut from its end
	Damaged        []Damage // ranges skipped in the last segment
}

// Stats are counters since Open.
type Stats struct {
	Appends int64 // records written
	Syncs   int64 // fsyncs of segment files (group commits + rotations)
	Bytes   int64 // record bytes written, headers included
}

// Log is an append-only, segmented record log. It is safe for concurrent use.
type Log struct {
	dir    string
	max    int64
	strict bool

	mu       sync.Mutex // guards everything below until syncMu
	files    map[uint32]*os.File
	order    []uint32 // segment numbers, ascending
	activeID uint32
	active   *os.File
	size     int64 // bytes in the active segment
	written  int64 // logical bytes appended since Open, across segments
	buf      []byte
	closed   bool
	failed   error // sticky: once a write or fsync fails, the log refuses work

	syncMu  sync.Mutex   // one fsync leader at a time
	durable atomic.Int64 // logical position known to be on disk

	appends, syncs, bytes atomic.Int64

	syncFile func(*os.File) error // test seam; (*os.File).Sync in production
}

func segName(id uint32) string { return fmt.Sprintf("seg-%08d.log", id) }

func parseSegName(name string) (uint32, bool) {
	var id uint32
	if n, err := fmt.Sscanf(name, "seg-%08d.log", &id); n != 1 || err != nil || segName(id) != name {
		return 0, false
	}
	return id, true
}

// Open opens or creates the log in dir and recovers the active segment.
func Open(dir string, opt Options) (*Log, Recovery, error) {
	var rec Recovery
	if opt.MaxSegmentBytes <= 0 {
		opt.MaxSegmentBytes = DefaultMaxSegmentBytes
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, rec, err
	}
	l := &Log{
		dir:    dir,
		max:    opt.MaxSegmentBytes,
		strict: opt.Strict,
		files:  map[uint32]*os.File{},
		syncFile: func(f *os.File) error {
			if err := faults.Hit(faults.LogSync, dir); err != nil {
				return err
			}
			return f.Sync()
		},
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, rec, err
	}
	for _, e := range entries {
		if id, ok := parseSegName(e.Name()); ok && e.Type().IsRegular() {
			l.order = append(l.order, id)
		}
	}
	sort.Slice(l.order, func(i, j int) bool { return l.order[i] < l.order[j] })
	rec.Segments = len(l.order)

	for _, id := range l.order {
		f, err := os.OpenFile(filepath.Join(dir, segName(id)), os.O_RDWR, 0)
		if err != nil {
			l.closeFiles()
			return nil, rec, err
		}
		l.files[id] = f
	}

	if len(l.order) == 0 {
		if err := l.startSegment(1); err != nil {
			l.closeFiles()
			return nil, rec, err
		}
		return l, rec, nil
	}

	// Only the last segment can have a torn tail: a segment is fsynced before
	// the next one is created, so earlier ones were complete. Their records
	// are still checked on every read, and by verify.
	l.activeID = l.order[len(l.order)-1]
	l.active = l.files[l.activeID]
	if err := l.recoverTail(&rec, opt.Durable); err != nil {
		l.closeFiles()
		return nil, rec, err
	}
	return l, rec, nil
}

// recoverTail finds every valid record of the last segment, and cuts off an
// unfinished write at its end (ADR 0024).
//
// A bad record alone doesn't say which of two things happened:
//   - valid records follow: skip the bad range and keep them;
//   - nothing valid follows: an unfinished write, unless it lies before
//     durable. Then it was complete once, and cutting it would hide damage.
func (l *Log) recoverTail(rec *Recovery, durable Position) error {
	path := filepath.Join(l.dir, segName(l.activeID))
	b, err := os.ReadFile(path) // bounded by MaxSegmentBytes (plus one record)
	if err != nil {
		return err
	}
	size := int64(len(b))
	safe := int64(0) // bytes of this segment known to have been on disk
	if durable.Segment == l.activeID {
		safe = min(durable.Offset, size)
	}
	l.size = size
	for off := int64(0); off < size; {
		if _, _, n, err := decode(b[off:]); err == nil {
			rec.TailRecords++
			off += int64(n)
			continue
		}
		skip, err := nextValid(bytes.NewReader(b), off, size)
		if err != nil {
			return err
		}
		if off+skip == size { // nothing valid follows
			l.size = max(off, safe)
			rec.TruncatedBytes = size - l.size
			skip = l.size - off
		}
		if skip > 0 {
			rec.Damaged = append(rec.Damaged, Damage{Segment: l.activeID, Offset: off, Length: skip, WasDurable: off < safe})
		}
		if rec.TruncatedBytes > 0 {
			break
		}
		off += skip
	}
	if l.strict && len(rec.Damaged) > 0 {
		return fmt.Errorf("%w: %s has %d damaged ranges, the first at offset %d", ErrCorrupt, segName(l.activeID),
			len(rec.Damaged), rec.Damaged[0].Offset)
	}
	if rec.TruncatedBytes > 0 {
		if err := l.active.Truncate(l.size); err != nil {
			return err
		}
	}
	// If doppel was killed, its last writes may be only in the page cache. They
	// read back fine, so the index will use them, but a power cut could still
	// take them away. Data before pointer: make them durable first.
	if size > safe {
		if err := l.syncFile(l.active); err != nil {
			return err
		}
	}
	if len(rec.Damaged) > 0 {
		// Leave the damaged file alone from now on. It is reported once, and not
		// taken for new damage at the next Open.
		return l.startSegment(l.activeID + 1)
	}
	return nil
}

// startSegment creates segment id and makes its name durable. Called with mu
// held (or before the Log is shared).
func (l *Log) startSegment(id uint32) error {
	f, err := os.OpenFile(filepath.Join(l.dir, segName(id)), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	// fsync of a file does not promise its directory entry is on disk. Without
	// this, a crash can leave fsynced data in a file that has no name.
	if err := syncDir(l.dir); err != nil {
		f.Close()
		return err
	}
	l.files[id] = f
	l.order = append(l.order, id)
	l.activeID, l.active, l.size = id, f, 0
	return nil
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

// Append writes one record. It is in the page cache, not yet durable: call
// Sync, or use Put.
func (l *Log) Append(fp Fingerprint, data []byte) (Location, error) {
	loc, _, err := l.append(fp, data)
	return loc, err
}

func (l *Log) append(fp Fingerprint, data []byte) (Location, int64, error) {
	if len(data) > MaxRecord {
		return Location{}, 0, fmt.Errorf("segment: record of %d bytes exceeds %d", len(data), MaxRecord)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return Location{}, 0, ErrClosed
	}
	if l.failed != nil {
		return Location{}, 0, l.failed
	}
	n := int64(headerSize + len(data))
	if l.size > 0 && l.size+n > l.max {
		if err := l.rotate(); err != nil {
			l.failed = err
			return Location{}, 0, err
		}
	}
	l.buf = encode(l.buf[:0], &fp, data)
	// One write call per record, at an explicit offset: no shared file
	// position to get out of step with l.size.
	err := faults.Hit(faults.LogWrite, l.dir)
	if err == nil {
		_, err = l.active.WriteAt(l.buf, l.size)
	} else if err == faults.ErrTorn {
		l.active.WriteAt(l.buf[:len(l.buf)/2], l.size)
	}
	if err != nil {
		// A partial write leaves bytes we can't account for; recovery on the
		// next Open will cut them off. Until then, refuse more work.
		l.failed = fmt.Errorf("segment: write failed, log must be reopened: %w", err)
		return Location{}, 0, l.failed
	}
	loc := Location{Segment: l.activeID, Offset: l.size, Length: uint32(len(data))}
	l.size += n
	l.written += n
	l.appends.Add(1)
	l.bytes.Add(n)
	return loc, l.written, nil
}

// rotate seals the active segment and starts the next. Called with mu held.
func (l *Log) rotate() error {
	if err := l.syncFile(l.active); err != nil {
		return fmt.Errorf("segment: sync before rotate: %w", err)
	}
	l.syncs.Add(1)
	storeMax(&l.durable, l.written) // everything so far is now on disk
	// The old file stays open: reads need it, and a concurrent Sync may be
	// fsyncing it right now.
	return l.startSegment(l.activeID + 1)
}

// Sync makes every record appended so far durable.
func (l *Log) Sync() error {
	l.mu.Lock()
	pos, closed := l.written, l.closed
	l.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return l.syncTo(pos)
}

// Put appends a record and returns once it is durable. Concurrent Puts share
// fsyncs.
func (l *Log) Put(fp Fingerprint, data []byte) (Location, error) {
	loc, end, err := l.append(fp, data)
	if err != nil {
		return loc, err
	}
	return loc, l.syncTo(end)
}

// syncTo returns once logical position pos is durable.
//
// Group commit, leader/follower style: callers queue on syncMu. The one that
// gets it (the leader) fsyncs everything written so far, which usually covers
// the callers queued behind it; they wake, see durable >= their position,
// and return without an fsync of their own.
func (l *Log) syncTo(pos int64) error {
	if l.durable.Load() >= pos {
		return nil
	}
	l.syncMu.Lock()
	defer l.syncMu.Unlock()
	if l.durable.Load() >= pos {
		return nil // a leader's fsync covered us
	}
	l.mu.Lock()
	if l.failed != nil {
		err := l.failed
		l.mu.Unlock()
		return err
	}
	if l.closed {
		l.mu.Unlock()
		return ErrClosed
	}
	f, end := l.active, l.written
	l.mu.Unlock()

	// Appends continue while we wait on the disk; they'll be in the next batch.
	if err := l.syncFile(f); err != nil {
		// After a failed fsync the kernel may have dropped the dirty pages and
		// a retry can "succeed" without writing them (PostgreSQL's fsyncgate).
		// The only safe answer is to stop and recover from disk on reopen.
		l.mu.Lock()
		l.failed = fmt.Errorf("segment: fsync failed, log must be reopened: %w", err)
		err = l.failed
		l.mu.Unlock()
		return err
	}
	l.syncs.Add(1)
	storeMax(&l.durable, end)
	return nil
}

func storeMax(a *atomic.Int64, v int64) {
	for {
		old := a.Load()
		if v <= old || a.CompareAndSwap(old, v) {
			return
		}
	}
}

// Read returns the record at loc, verifying its checksum.
func (l *Log) Read(loc Location) (Fingerprint, []byte, error) {
	l.mu.Lock()
	f, ok := l.files[loc.Segment]
	closed := l.closed
	l.mu.Unlock()
	if closed {
		return Fingerprint{}, nil, ErrClosed
	}
	if !ok || loc.Length > MaxRecord || loc.Offset < 0 {
		return Fingerprint{}, nil, fmt.Errorf("segment: no record at %+v", loc)
	}
	fault := faults.Hit(faults.LogRead, l.dir)
	if fault != nil && fault != faults.ErrFlip {
		return Fingerprint{}, nil, fmt.Errorf("segment: read %+v: %w", loc, fault)
	}
	b := make([]byte, headerSize+int(loc.Length))
	if _, err := f.ReadAt(b, loc.Offset); err != nil {
		return Fingerprint{}, nil, fmt.Errorf("segment: read %+v: %w", loc, err)
	}
	if fault == faults.ErrFlip {
		b[len(b)/2] ^= 1
	}
	fp, data, _, err := decode(b)
	if err != nil {
		return Fingerprint{}, nil, fmt.Errorf("%w: %s offset %d", ErrCorrupt, segName(loc.Segment), loc.Offset)
	}
	return fp, data, nil
}

// Scan calls fn for every valid record in log order. It is how the index is
// rebuilt from the data. Damaged ranges are skipped and returned: one bad byte
// must not cost the records around it. It sees records appended before the
// call; ones appended during it may or may not be included.
func (l *Log) Scan(fn func(Location, Fingerprint) error) ([]Damage, error) {
	return l.ScanFrom(Position{}, fn)
}

// Position is a point in the log: a segment and a byte offset in it. The zero
// Position is the start of the log.
type Position struct {
	Segment uint32
	Offset  int64
}

// ErrBadPosition means ScanFrom was given a position that isn't in the log.
var ErrBadPosition = errors.New("segment: position not in log")

// End returns the position just after the last record appended. Records
// before it were appended; whether they are durable depends on the caller
// (Put returns only after fsync).
func (l *Log) End() Position {
	l.mu.Lock()
	defer l.mu.Unlock()
	return Position{Segment: l.activeID, Offset: l.size}
}

// ScanFrom is Scan starting at from, which must be a record boundary such as
// one returned by End. Replaying only the tail after a checkpoint is what
// makes reopening a large store fast.
func (l *Log) ScanFrom(from Position, fn func(Location, Fingerprint) error) ([]Damage, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, ErrClosed
	}
	var ids []uint32
	var files []*os.File
	found := from.Segment == 0
	for _, id := range l.order {
		if id < from.Segment {
			continue
		}
		found = found || id == from.Segment
		ids = append(ids, id)
		files = append(files, l.files[id])
	}
	activeSize := l.size
	l.mu.Unlock()
	if !found {
		return nil, fmt.Errorf("%w: segment %d", ErrBadPosition, from.Segment)
	}

	var damaged []Damage
	for i, id := range ids {
		size := activeSize
		if i < len(ids)-1 {
			st, err := files[i].Stat()
			if err != nil {
				return nil, err
			}
			size = st.Size()
		}
		start := int64(0)
		if id == from.Segment {
			start = from.Offset
		}
		if start < 0 || start > size {
			return nil, fmt.Errorf("%w: %s offset %d, segment has %d bytes", ErrBadPosition, segName(id), start, size)
		}
		b := make([]byte, size-start)
		if _, err := files[i].ReadAt(b, start); err != nil {
			return nil, err
		}
		for off := 0; off < len(b); {
			fp, data, n, err := decode(b[off:])
			if err != nil {
				skip, err := nextValid(bytes.NewReader(b), int64(off), int64(len(b)))
				if err != nil {
					return nil, err
				}
				// Everything in the log by now is durable: see recoverTail and rotate.
				damaged = append(damaged, Damage{Segment: id, Offset: start + int64(off), Length: skip, WasDurable: true})
				off += int(skip)
				continue
			}
			if err := fn(Location{Segment: id, Offset: start + int64(off), Length: uint32(len(data))}, fp); err != nil {
				return nil, err
			}
			off += n
		}
	}
	return damaged, nil
}

// Seal starts a new active segment if the current one holds any records, so
// that everything written so far sits in sealed segments. GC calls it first:
// otherwise up to a whole segment of garbage could never be reclaimed.
func (l *Log) Seal() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if l.failed != nil {
		return l.failed
	}
	if l.size == 0 {
		return nil
	}
	if err := l.rotate(); err != nil {
		l.failed = err
		return err
	}
	return nil
}

// SegmentInfo describes one segment file.
type SegmentInfo struct {
	ID     uint32
	Size   int64
	Active bool // the one being appended to; never compacted or removed
}

// Segments lists the segment files, oldest first.
func (l *Log) Segments() ([]SegmentInfo, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, ErrClosed
	}
	out := make([]SegmentInfo, 0, len(l.order))
	for _, id := range l.order {
		info := SegmentInfo{ID: id, Active: id == l.activeID}
		if info.Active {
			info.Size = l.size
		} else {
			st, err := l.files[id].Stat()
			if err != nil {
				return nil, err
			}
			info.Size = st.Size()
		}
		out = append(out, info)
	}
	return out, nil
}

// ScanSegment calls fn for every record of one sealed segment.
func (l *Log) ScanSegment(id uint32, fn func(Location, Fingerprint) error) error {
	l.mu.Lock()
	f, ok := l.files[id]
	active, closed := id == l.activeID, l.closed
	l.mu.Unlock()
	switch {
	case closed:
		return ErrClosed
	case !ok:
		return fmt.Errorf("%w: segment %d", ErrBadPosition, id)
	case active:
		return fmt.Errorf("segment: %d is the active segment", id)
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	b := make([]byte, st.Size())
	if _, err := f.ReadAt(b, 0); err != nil {
		return err
	}
	for off := 0; off < len(b); {
		fp, data, n, err := decode(b[off:])
		if err != nil {
			return fmt.Errorf("%w: %s offset %d", ErrCorrupt, segName(id), off)
		}
		if err := fn(Location{Segment: id, Offset: int64(off), Length: uint32(len(data))}, fp); err != nil {
			return err
		}
		off += n
	}
	return nil
}

// Remove deletes a sealed segment file. The caller must make sure nothing
// points into it any more (GC moves live records out first). The directory
// is fsynced, so the removal itself is durable.
func (l *Log) Remove(id uint32) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	f, ok := l.files[id]
	if !ok {
		return fmt.Errorf("%w: segment %d", ErrBadPosition, id)
	}
	if id == l.activeID {
		return fmt.Errorf("segment: refusing to remove the active segment %d", id)
	}
	f.Close()
	if err := os.Remove(filepath.Join(l.dir, segName(id))); err != nil {
		return err
	}
	delete(l.files, id)
	for i, x := range l.order {
		if x == id {
			l.order = append(l.order[:i], l.order[i+1:]...)
			break
		}
	}
	return syncDir(l.dir)
}

// Failed returns the write or fsync error after which the log refuses new
// records, or nil. Only opening it again helps.
func (l *Log) Failed() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failed
}

// Stats returns counters since Open.
func (l *Log) Stats() Stats {
	return Stats{Appends: l.appends.Load(), Syncs: l.syncs.Load(), Bytes: l.bytes.Load()}
}

// Close syncs and closes the log.
func (l *Log) Close() error {
	err := l.Sync()
	if errors.Is(err, ErrClosed) {
		return nil
	}
	l.syncMu.Lock() // wait for an in-flight leader
	defer l.syncMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if cerr := l.closeFiles(); err == nil {
		err = cerr
	}
	return err
}

func (l *Log) closeFiles() error {
	var first error
	for _, f := range l.files {
		if err := f.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
