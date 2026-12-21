// Package store is doppel's content-addressed chunk store: the segment log
// (data) plus the index (fingerprint → location), with dedupe on write
// (ADR 0010).
//
// Rules it keeps:
//   - data before pointer: an index entry is added only after the fsync that
//     made its record durable;
//   - the index is rebuildable: a lost or damaged checkpoint costs time, never
//     data;
//   - a checkpoint covers exactly the records before its position, so replay
//     starts there.
package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vinaysinghts/doppel/internal/index"
	"github.com/vinaysinghts/doppel/internal/segment"
)

const (
	logDir   = "log"
	ckptName = "index.ckpt"
)

// Options configure a Store.
type Options struct {
	MaxSegmentBytes int64 // 0 means segment.DefaultMaxSegmentBytes
}

// OpenReport says how the index was rebuilt.
type OpenReport struct {
	Log        segment.Recovery
	Checkpoint string // "loaded", "none", or why it was ignored
	FromCkpt   int    // entries read from the checkpoint
	Replayed   int    // log records scanned after it
	Entries    int    // index size when ready
	Took       time.Duration
}

// Stats are counters since Open.
type Stats struct {
	Entries int
	Log     segment.Stats
	Orphans int64 // records written but beaten to the index by an identical chunk
}

// Store is safe for concurrent use.
type Store struct {
	dir string
	log *segment.Log
	idx *index.Index

	// barrier: batches hold it shared from first Add to Commit; Checkpoint
	// takes it exclusively, so no record is ever before the checkpoint's
	// position yet missing from its entries.
	barrier sync.RWMutex

	orphans atomic.Int64
}

// Fingerprint is the store's chunk hash: SHA-256, fixed for the life of a
// store (ADR 0006: never chosen automatically).
func Fingerprint(data []byte) segment.Fingerprint { return sha256.Sum256(data) }

// Open opens or creates a store in dir.
func Open(dir string, opt Options) (*Store, OpenReport, error) {
	start := time.Now()
	var rep OpenReport
	log, rec, err := segment.Open(filepath.Join(dir, logDir), segment.Options{MaxSegmentBytes: opt.MaxSegmentBytes})
	if err != nil {
		return nil, rep, err
	}
	rep.Log = rec
	s := &Store{dir: dir, log: log}

	replay := func(from segment.Position) error {
		return log.ScanFrom(from, func(loc segment.Location, fp segment.Fingerprint) error {
			rep.Replayed++
			s.idx.Add(fp, loc) // a duplicate here is an orphan from before: first copy wins
			return nil
		})
	}

	c, err := index.ReadCheckpoint(filepath.Join(dir, ckptName))
	switch {
	case err == nil:
		s.idx = index.FromCheckpoint(c)
		rep.Checkpoint, rep.FromCkpt = "loaded", len(c.Entries)
		if err := replay(c.Covers); err != nil {
			if !errors.Is(err, segment.ErrBadPosition) {
				log.Close()
				return nil, rep, err
			}
			// The log is shorter than the checkpoint claims (e.g. recovery cut
			// records the checkpoint saw). The checkpoint can't be trusted.
			rep.Checkpoint = "ignored: " + err.Error()
			s.idx, rep.FromCkpt, rep.Replayed = nil, 0, 0
		}
	case errors.Is(err, index.ErrNoCheckpoint):
		rep.Checkpoint = "none"
	case errors.Is(err, index.ErrBadCheckpoint):
		rep.Checkpoint = "ignored: " + err.Error()
	default:
		log.Close()
		return nil, rep, err
	}
	if s.idx == nil {
		s.idx = index.New(0)
		if err := replay(segment.Position{}); err != nil {
			log.Close()
			return nil, rep, err
		}
	}
	rep.Entries = s.idx.Len()
	rep.Took = time.Since(start)
	return s, rep, nil
}

// Batch adds chunks with one fsync for the whole batch, e.g. one file.
type Batch struct {
	s       *Store
	pending []index.Entry
	seen    map[segment.Fingerprint]struct{}
	done    bool

	Chunks, New, Dups int
	NewBytes          int64
}

// NewBatch starts a batch. It must be finished with Commit.
func (s *Store) NewBatch() *Batch {
	s.barrier.RLock()
	return &Batch{s: s, seen: map[segment.Fingerprint]struct{}{}}
}

// Add stores data unless an identical chunk is already stored or pending in
// this batch. data is not retained.
func (b *Batch) Add(data []byte) (segment.Fingerprint, bool, error) {
	fp := Fingerprint(data)
	b.Chunks++
	if _, ok := b.s.idx.Get(fp); ok {
		b.Dups++
		return fp, true, nil
	}
	if _, ok := b.seen[fp]; ok {
		b.Dups++
		return fp, true, nil
	}
	loc, err := b.s.log.Append(fp, data)
	if err != nil {
		return fp, false, err
	}
	b.seen[fp] = struct{}{}
	b.pending = append(b.pending, index.Entry{FP: fp, Loc: loc})
	b.New++
	b.NewBytes += int64(len(data))
	return fp, false, nil
}

// Commit makes the batch durable, then indexes it. Even after an error the
// batch is finished; records appended but not indexed are found again by
// replay on the next Open.
func (b *Batch) Commit() error {
	if b.done {
		return errors.New("store: batch already committed")
	}
	b.done = true
	defer b.s.barrier.RUnlock()
	if len(b.pending) == 0 {
		return nil
	}
	if err := b.s.log.Sync(); err != nil { // data first ...
		return err
	}
	for _, e := range b.pending { // ... then the pointers
		if !b.s.idx.Add(e.FP, e.Loc) {
			b.s.orphans.Add(1) // another batch stored the same chunk first
		}
	}
	return nil
}

// Put stores one chunk durably and returns its fingerprint and whether it was
// already stored.
func (s *Store) Put(data []byte) (segment.Fingerprint, bool, error) {
	b := s.NewBatch()
	fp, dup, err := b.Add(data)
	if cerr := b.Commit(); err == nil {
		err = cerr
	}
	return fp, dup, err
}

// ErrNotFound means no chunk has that fingerprint.
var ErrNotFound = errors.New("store: chunk not found")

// Get returns the chunk with fingerprint fp, verified end to end: the record's
// CRC and a fresh hash of the data must both match.
func (s *Store) Get(fp segment.Fingerprint) ([]byte, error) {
	loc, ok := s.idx.Get(fp)
	if !ok {
		return nil, ErrNotFound
	}
	gotFP, data, err := s.log.Read(loc)
	if err != nil {
		return nil, err
	}
	if gotFP != fp || Fingerprint(data) != fp {
		return nil, fmt.Errorf("%w: fingerprint mismatch at %+v", segment.ErrCorrupt, loc)
	}
	return data, nil
}

// Checkpoint saves the index so the next Open replays only newer records.
func (s *Store) Checkpoint() (int, error) {
	s.barrier.Lock() // wait for in-flight batches; no new ones start
	covers := s.log.End()
	entries := s.idx.Entries()
	s.barrier.Unlock() // sorting and writing happen without blocking writers
	return len(entries), index.WriteCheckpoint(filepath.Join(s.dir, ckptName), index.Checkpoint{Covers: covers, Entries: entries})
}

// Scan calls fn for every record in the log, in order.
func (s *Store) Scan(fn func(segment.Location, segment.Fingerprint) error) error {
	return s.log.Scan(fn)
}

// Read reads one record by location (for verification tools).
func (s *Store) Read(loc segment.Location) (segment.Fingerprint, []byte, error) {
	return s.log.Read(loc)
}

// Lookup returns where fp is stored.
func (s *Store) Lookup(fp segment.Fingerprint) (segment.Location, bool) { return s.idx.Get(fp) }

// Stats returns counters since Open.
func (s *Store) Stats() Stats {
	return Stats{Entries: s.idx.Len(), Log: s.log.Stats(), Orphans: s.orphans.Load()}
}

// Close writes a checkpoint (so the next Open is fast) and closes the log.
func (s *Store) Close() error {
	_, err := s.Checkpoint()
	if cerr := s.log.Close(); err == nil {
		err = cerr
	}
	return err
}
