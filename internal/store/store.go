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
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vinaysinghts/doppel/internal/index"
	"github.com/vinaysinghts/doppel/internal/segment"
)

const (
	logDir   = "log"
	ckptName = "index.ckpt"
	lockName = "lock"
)

// ErrLocked means another process has the store open. Two writers would
// break every rule in this package (and GC racing an ingest could delete a
// chunk the ingest just deduped against).
var ErrLocked = errors.New("store: in use by another doppel process")

// Options configure a Store.
type Options struct {
	MaxSegmentBytes int64 // 0 means segment.DefaultMaxSegmentBytes
	// Logger receives the store's events: index rebuild, checkpoints, and at
	// Debug level every batch commit and orphan. nil means silent. The store
	// never decides where logs go; the program that uses it does.
	Logger *slog.Logger
	// ObserveFsync, if set, is told how long each batch waited for its fsync.
	// It is called from many goroutines at once.
	ObserveFsync func(time.Duration)
}

// OpenReport says how the index was rebuilt.
type OpenReport struct {
	Log        segment.Recovery
	Damaged    []segment.Damage // ranges of the log skipped while opening
	Unindexed  int              // chunks forgotten because they lie in one
	Checkpoint string           // "loaded", "none", or why it was ignored
	FromCkpt   int              // entries read from the checkpoint
	Replayed   int              // log records scanned after it
	Entries    int              // index size when ready
	Took       time.Duration
}

// Stats are counters since Open.
type Stats struct {
	Entries int
	Log     segment.Stats
	Shared  int64 // duplicate writes avoided: chunk was in flight in another batch
	Orphans int64 // records written but beaten to the index by an identical chunk
}

// Store is safe for concurrent use.
type Store struct {
	dir    string
	log    *segment.Log
	idx    *index.Index
	logger *slog.Logger
	lock   *os.File // held until Close

	observeFsync func(time.Duration) // never nil

	// needCkpt is true when the checkpoint on disk doesn't cover the log:
	// none was loaded, or records had to be replayed after it.
	needCkpt bool
	// ckptAppends is the log's append count when the last checkpoint was
	// taken: Close skips the checkpoint if nothing was appended since.
	ckptAppends atomic.Int64

	// batches holds, for every unfinished batch, where the log ended when it
	// began. Its records may be in the log but not in the index yet, so a
	// checkpoint must not claim to cover anything after the earliest one.
	batchMu sync.Mutex
	batches map[*Batch]segment.Position

	// sessions are the users that may hold references to chunks no snapshot
	// has yet: backups, restores, API requests. GC waits for some of them.
	sessionMu sync.Mutex
	sessions  map[*session]struct{}

	gcMu sync.Mutex // one GC at a time

	// inflight holds chunks appended to the log but not yet indexed, so a
	// second batch meeting the same new chunk reuses the record instead of
	// writing a copy (ADR 0015). The lock covers "look up, else append and
	// register" as one step; it is never held across an fsync, and no batch
	// ever waits for another batch, so there is nothing to deadlock on.
	inflightMu sync.Mutex
	inflight   map[segment.Fingerprint]segment.Location

	orphans atomic.Int64 // should stay 0; kept as an alarm
	shared  atomic.Int64
}

// Fingerprint is the store's chunk hash: SHA-256, fixed for the life of a
// store (ADR 0006: never chosen automatically).
func Fingerprint(data []byte) segment.Fingerprint { return sha256.Sum256(data) }

// Exists reports whether dir holds a store. Open creates one if not, which is
// wrong for commands that only make sense on an existing store: a mistyped
// path would verify as "0 bad".
func Exists(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, logDir))
	return err == nil && st.IsDir()
}

// Open opens or creates a store in dir.
func Open(dir string, opt Options) (*Store, OpenReport, error) {
	start := time.Now()
	var rep OpenReport
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, rep, err
	}
	lock, err := lockDir(filepath.Join(dir, lockName))
	if err != nil {
		return nil, rep, err
	}
	// The checkpoint comes first: it says how far the log was once durable.
	c, ckptErr := index.ReadCheckpoint(filepath.Join(dir, ckptName))
	log, rec, err := segment.Open(filepath.Join(dir, logDir), segment.Options{MaxSegmentBytes: opt.MaxSegmentBytes, Durable: c.Covers})
	if err != nil {
		lock.Close()
		return nil, rep, err
	}
	rep.Log, rep.Damaged = rec, rec.Damaged
	logger := opt.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	observe := opt.ObserveFsync
	if observe == nil {
		observe = func(time.Duration) {}
	}
	s := &Store{dir: dir, log: log, logger: logger, lock: lock, observeFsync: observe,
		inflight: map[segment.Fingerprint]segment.Location{},
		batches:  map[*Batch]segment.Position{}, sessions: map[*session]struct{}{}}
	fail := func(err error) (*Store, OpenReport, error) {
		log.Close()
		lock.Close()
		return nil, rep, err
	}
	logger.Debug("segment log opened", "segments", rec.Segments, "tail_records", rec.TailRecords,
		"truncated_bytes", rec.TruncatedBytes)

	replay := func(from segment.Position) error {
		damaged, err := log.ScanFrom(from, func(loc segment.Location, fp segment.Fingerprint) error {
			rep.Replayed++
			s.idx.Add(fp, loc) // a duplicate here is an orphan from before: first copy wins
			return nil
		})
		for _, d := range damaged { // recovery has seen those of the last segment
			if !slices.ContainsFunc(rep.Damaged, func(x segment.Damage) bool { return x.Segment == d.Segment && x.Offset == d.Offset }) {
				rep.Damaged = append(rep.Damaged, d)
			}
		}
		return err
	}

	switch err := ckptErr; {
	case err == nil:
		s.idx = index.FromCheckpoint(c)
		rep.Checkpoint, rep.FromCkpt = "loaded", len(c.Entries)
		if err := replay(c.Covers); err != nil {
			if !errors.Is(err, segment.ErrBadPosition) {
				return fail(err)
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
		return fail(err)
	}
	if s.idx == nil {
		s.idx = index.New(0)
		if err := replay(segment.Position{}); err != nil {
			return fail(err)
		}
	}
	if len(rec.Damaged) > 0 {
		// The checkpoint may still list chunks in there. Forget them: a chunk
		// that can't be read must not count as stored. The next backup that has
		// it writes a good copy, and older snapshots can use that too.
		var gone []index.Entry
		s.idx.Each(func(e index.Entry, _ index.Flags) {
			if slices.ContainsFunc(rec.Damaged, func(d segment.Damage) bool { return d.Has(e.Loc) }) {
				gone = append(gone, e)
			}
		})
		rep.Unindexed = s.idx.Drop(gone)
	}
	for _, d := range rep.Damaged {
		logger.Warn("damage in the log, skipped", "segment", d.Segment, "offset", d.Offset, "bytes", d.Length,
			"was_durable", d.WasDurable)
	}
	rep.Entries = s.idx.Len()
	rep.Took = time.Since(start)
	s.needCkpt = rep.Checkpoint != "loaded" || rep.Replayed > 0 || len(rep.Damaged) > 0
	logger.Info("index ready", "checkpoint", rep.Checkpoint, "from_checkpoint", rep.FromCkpt,
		"replayed", rep.Replayed, "entries", rep.Entries, "took", rep.Took)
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
	Orphans           int
	Shared            int // chunks another batch was writing at the same moment

	// Where the batch's time went, for tracing. Add and Commit fill these.
	HashTime, IndexTime, AppendTime, SyncTime time.Duration
}

// NewBatch starts a batch. It must be finished with Commit.
func (s *Store) NewBatch() *Batch {
	b := &Batch{s: s, seen: map[segment.Fingerprint]struct{}{}}
	s.batchMu.Lock() // before the first Append, or a checkpoint could miss it
	s.batches[b] = s.log.End()
	s.batchMu.Unlock()
	return b
}

func (s *Store) endBatch(b *Batch) {
	s.batchMu.Lock()
	delete(s.batches, b)
	s.batchMu.Unlock()
}

type session struct{ done chan struct{} }

// Begin says that the caller may come to depend on chunks it finds in the
// store, until it calls the returned function. A backup's session must last
// until its snapshot is saved.
func (s *Store) Begin() (end func()) {
	x := &session{done: make(chan struct{})}
	s.sessionMu.Lock()
	s.sessions[x] = struct{}{}
	s.sessionMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.sessionMu.Lock()
			delete(s.sessions, x)
			s.sessionMu.Unlock()
			close(x.done)
		})
	}
}

// running returns the sessions open at this moment.
func (s *Store) running() []*session {
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	out := make([]*session, 0, len(s.sessions))
	for x := range s.sessions {
		out = append(out, x)
	}
	return out
}

// Add stores data unless an identical chunk is already stored or pending in
// this batch. data is not retained.
func (b *Batch) Add(data []byte) (segment.Fingerprint, bool, error) {
	t0 := time.Now()
	fp := Fingerprint(data)
	t1 := time.Now()
	b.HashTime += t1.Sub(t0)
	b.Chunks++
	_, stored := b.s.idx.Use(fp)
	_, pending := b.seen[fp]
	t2 := time.Now()
	b.IndexTime += t2.Sub(t1)
	if stored || pending {
		b.Dups++
		return fp, true, nil
	}
	loc, state, err := b.s.claim(fp, data)
	b.AppendTime += time.Since(t2)
	if err != nil {
		return fp, false, err
	}
	if state == claimStored {
		b.Dups++
		return fp, true, nil
	}
	b.seen[fp] = struct{}{}
	b.pending = append(b.pending, index.Entry{FP: fp, Loc: loc})
	if state == claimShared {
		// Someone else wrote the record, but it may not be durable yet. It is
		// in our pending list, so our own Commit fsyncs the log past it.
		b.Dups++
		b.Shared++
		b.s.shared.Add(1)
		return fp, true, nil
	}
	b.New++
	b.NewBytes += int64(len(data))
	return fp, false, nil
}

type claimState int

const (
	claimNew    claimState = iota // we appended it
	claimShared                   // another batch appended it; not indexed yet
	claimStored                   // indexed since we last looked
)

// claim finds or creates the one record for fp, as a single atomic step.
func (s *Store) claim(fp segment.Fingerprint, data []byte) (segment.Location, claimState, error) {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	// Look again: the owner may have committed since Add's lock-free check.
	// Commit indexes before it unregisters, so one of the two always has it.
	if loc, ok := s.idx.Use(fp); ok {
		return loc, claimStored, nil
	}
	if loc, ok := s.inflight[fp]; ok {
		return loc, claimShared, nil
	}
	loc, err := s.log.Append(fp, data)
	if err != nil {
		return loc, claimNew, err
	}
	s.inflight[fp] = loc
	return loc, claimNew, nil
}

// Commit makes the batch durable, then indexes it. Even after an error the
// batch is finished; records appended but not indexed are found again by
// replay on the next Open.
func (b *Batch) Commit() error {
	if b.done {
		return errors.New("store: batch already committed")
	}
	b.done = true
	defer b.s.endBatch(b) // after indexing
	if len(b.pending) == 0 {
		return nil
	}
	t0 := time.Now()
	err := b.s.log.Sync() // data first ...
	b.SyncTime = time.Since(t0)
	b.s.observeFsync(b.SyncTime)
	if err != nil {
		return err
	}
	for _, e := range b.pending { // ... then the pointers
		if b.s.idx.Add(e.FP, e.Loc) {
			continue
		}
		// Already indexed: normal if a batch sharing this record got here first.
		if cur, _ := b.s.idx.Get(e.FP); cur != e.Loc {
			b.Orphans++ // a second copy exists: claim should make this impossible
			b.s.orphans.Add(1)
			b.s.logger.Debug("orphan", "fingerprint", hex.EncodeToString(e.FP[:6]),
				"segment", e.Loc.Segment, "offset", e.Loc.Offset, "bytes", e.Loc.Length)
		}
	}
	b.s.inflightMu.Lock() // only after indexing: see claim
	for _, e := range b.pending {
		delete(b.s.inflight, e.FP)
	}
	b.s.inflightMu.Unlock()
	b.s.logger.Debug("batch committed", "new", b.New, "dups", b.Dups, "new_bytes", b.NewBytes,
		"orphans", b.Orphans, "fsync_wait", b.SyncTime)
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
	for {
		if !ok {
			return nil, ErrNotFound
		}
		gotFP, data, err := s.log.Read(loc)
		if err == nil && (gotFP != fp || Fingerprint(data) != fp) {
			err = fmt.Errorf("%w: fingerprint mismatch at %+v", segment.ErrCorrupt, loc)
		}
		if err == nil {
			return data, nil
		}
		// GC may have moved the chunk and deleted the old segment since we
		// looked. If it is somewhere else now, read it there.
		now, still := s.idx.Get(fp)
		if still && now == loc {
			return nil, err
		}
		loc, ok = now, still
	}
}

// Checkpoint saves the index so the next Open replays only newer records.
//
// It doesn't stop writers. It covers the log only up to the first record that
// an unfinished batch may have written; later records are replayed. Replaying
// one that the checkpoint already has changes nothing.
func (s *Store) Checkpoint() (int, error) {
	t0 := time.Now()
	appends := s.log.Stats().Appends
	s.batchMu.Lock()
	covers := s.log.End()
	open := len(s.batches)
	for _, p := range s.batches {
		if p.Segment < covers.Segment || (p.Segment == covers.Segment && p.Offset < covers.Offset) {
			covers = p
		}
	}
	s.batchMu.Unlock()
	// Recovery relies on everything before covers being on disk. It is already,
	// unless an fsync failed; then this fails too.
	if err := s.log.Sync(); err != nil {
		return 0, err
	}
	// The entries come second: everything before covers is indexed by now.
	n, err := s.writeCheckpoint(covers, s.idx.Entries(), t0)
	if err == nil && open == 0 {
		s.ckptAppends.Store(appends)
	}
	return n, err
}

func (s *Store) writeCheckpoint(covers segment.Position, entries []index.Entry, t0 time.Time) (int, error) {
	err := index.WriteCheckpoint(filepath.Join(s.dir, ckptName), index.Checkpoint{Covers: covers, Entries: entries})
	if err != nil {
		s.logger.Error("checkpoint failed", "err", err)
		return len(entries), err
	}
	s.logger.Info("checkpoint written", "entries", len(entries), "covers_segment", covers.Segment,
		"covers_offset", covers.Offset, "took", time.Since(t0))
	return len(entries), nil
}

// Scan calls fn for every valid record in the log, in order, and returns the
// damaged ranges it skipped.
func (s *Store) Scan(fn func(segment.Location, segment.Fingerprint) error) ([]segment.Damage, error) {
	return s.log.Scan(fn)
}

// Read reads one record by location (for verification tools).
func (s *Store) Read(loc segment.Location) (segment.Fingerprint, []byte, error) {
	return s.log.Read(loc)
}

// Each calls fn for every chunk in the index, in no order, while others go on
// using the store. fn must not use the store.
func (s *Store) Each(fn func(index.Entry)) {
	s.idx.Each(func(e index.Entry, _ index.Flags) { fn(e) })
}

// Segments lists the log's segment files, oldest first.
func (s *Store) Segments() ([]segment.SegmentInfo, error) { return s.log.Segments() }

// CheckSegment reads one whole segment, reporting damage without stopping at
// it. See segment.Log.CheckSegment.
func (s *Store) CheckSegment(id uint32, buf []byte, fn func(segment.Location, segment.Fingerprint, []byte, error) error) ([]byte, error) {
	return s.log.CheckSegment(id, buf, fn)
}

// Use reports whether the store has fp, for a caller that will refer to it: it
// keeps GC from deleting the chunk before the caller's session ends.
func (s *Store) Use(fp segment.Fingerprint) (segment.Location, bool) { return s.idx.Use(fp) }

// Lookup returns where fp is stored, for reading or inspection only. See Use.
func (s *Store) Lookup(fp segment.Fingerprint) (segment.Location, bool) { return s.idx.Get(fp) }

// Failed says why the store refuses new data, or nil. See segment.Log.Failed.
func (s *Store) Failed() error { return s.log.Failed() }

// Stats returns counters since Open.
func (s *Store) Stats() Stats {
	return Stats{Entries: s.idx.Len(), Log: s.log.Stats(), Orphans: s.orphans.Load(), Shared: s.shared.Load()}
}

// Close writes a checkpoint if the store changed since it was opened (so the
// next Open is fast), and closes the log. A read-only session (restore,
// verify, stats) writes nothing.
func (s *Store) Close() error {
	var err error
	n := s.log.Stats().Appends
	if n != s.ckptAppends.Load() || (s.needCkpt && n == 0) {
		_, err = s.Checkpoint()
	}
	if cerr := s.log.Close(); err == nil {
		err = cerr
	}
	s.lock.Close() // releases the flock
	return err
}

// Usage is what can be learned about a store without opening it, so it works
// while another process (or a running job) holds the lock.
type Usage struct {
	LogBytes int64 `json:"log_bytes"`
	Segments int   `json:"segments"`
	Chunks   int64 `json:"chunks"` // from the last checkpoint
}

// ReadUsage measures the store in dir. A folder that isn't a store is an error.
func ReadUsage(dir string) (Usage, error) {
	var u Usage
	entries, err := os.ReadDir(filepath.Join(dir, logDir))
	if err != nil {
		return u, err
	}
	for _, e := range entries {
		// GC may delete a segment between the listing and the stat.
		if info, err := e.Info(); err == nil && filepath.Ext(e.Name()) == ".log" {
			u.LogBytes += info.Size()
			u.Segments++
		}
	}
	u.Chunks, _ = index.CheckpointCount(filepath.Join(dir, ckptName))
	return u, nil
}
