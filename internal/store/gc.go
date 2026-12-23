package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/vinaysinghts/doppel/internal/index"
	"github.com/vinaysinghts/doppel/internal/segment"
)

// GCOptions control a garbage collection pass.
type GCOptions struct {
	// MinGarbage: a segment is compacted only when at least this share
	// of its bytes is garbage (0.2 = 20%). Copying a mostly-live segment to
	// free a little space costs more writes than it saves.
	MinGarbage float64
	// DryRun measures garbage without changing anything.
	DryRun bool
	// Logger gets this pass's events; nil means the store's own logger.
	Logger *slog.Logger
}

// GCReport says what a pass found and did.
type GCReport struct {
	LiveChunks    int           // fingerprints the snapshots reference
	Segments      int           // segments examined
	LiveBytes     int64         // record bytes still needed
	GarbageBytes  int64         // record bytes nothing needs: unreferenced chunks and orphan copies
	Compacted     int           // segments rewritten or dropped
	CopiedBytes   int64         // live bytes moved out of compacted segments
	FreedBytes    int64         // segment file bytes deleted
	IndexDropped  int           // index entries removed (chunks no snapshot uses)
	Flagged       int           // chunks marked prunable
	Rescued       int           // of those, needed after all by a backup that ran meanwhile
	Waited        time.Duration // for jobs that were running when marking ended
	MissingChunks int           // referenced by a snapshot but not in the store: damage, reported
	Took          time.Duration
}

// gcHook lets tests crash GC between steps. nil in production.
var gcHook func(step string) error

// gcNoWait skips step 2, to show in a test that data is lost without it.
var gcNoWait bool

func (s *Store) hook(step string) error {
	if gcHook != nil {
		return gcHook(step)
	}
	return nil
}

// Marker finds the chunks that snapshots need. Each call returns those of the
// snapshots it has not returned before: first all of them, later only new
// ones. If any snapshot can't be read completely it must return an error, or
// GC would delete what that snapshot needs.
type Marker func() (map[segment.Fingerprint]struct{}, error)

// ErrGCRunning means another GC of this store has not finished.
var ErrGCRunning = errors.New("store: a garbage collection is already running")

// RecordHeader is what a record takes in the log besides its data.
const RecordHeader = 44

// segUse is what the index says about one segment.
type segUse struct {
	live    int64 // bytes of records in use
	entries int   // records the index points at, flagged ones included
}

type move struct {
	fp       segment.Fingerprint
	old, new segment.Location
}

// GC deletes chunks that no snapshot needs, while backups and restores go on
// (ADR 0022). A chunk goes from live to prunable to claimed:
//
//  1. Mark: read all snapshots, flag every other chunk Prunable.
//  2. Wait for the sessions that are open now. They may have found a chunk
//     before it was flagged. Sessions that begin later see the flag, so GC
//     doesn't wait for them, however many come.
//  3. Look at snapshots saved since step 1, and make their chunks live again.
//  4. Pick segments with enough garbage. Claim their prunable chunks; all
//     others become live again and can still be used by later backups.
//  5. Copy the live records of those segments to the end of the log, fsync,
//     point the index at the copies, drop claimed entries, write a checkpoint,
//     delete the segment files.
//
// Until step 4 a backup that needs a flagged chunk simply takes it back. After
// it, the backup stores the chunk again, and the index keeps the new copy.
//
// Crash safety: flags exist only in memory, so a crash in steps 1 to 4 leaves
// everything live. In step 5, copies are durable before the index points at
// them, and the index is saved before a file is deleted. At no point does a
// saved index point at data that isn't on disk.
//
// GC can be canceled until step 5 begins to change the index.
func (s *Store) GC(ctx context.Context, mark Marker, opt GCOptions) (GCReport, error) {
	start := time.Now()
	var rep GCReport
	logger := opt.Logger
	if logger == nil {
		logger = s.logger
	}
	if !s.gcMu.TryLock() {
		return rep, ErrGCRunning
	}
	defer s.gcMu.Unlock()

	// 1. mark
	live, err := mark()
	if err != nil {
		return rep, err
	}
	rep.LiveChunks = len(live)
	for fp := range live {
		if _, ok := s.idx.Get(fp); !ok {
			rep.MissingChunks++ // GC can't make this worse, but someone must know
		}
	}
	if rep.MissingChunks > 0 {
		logger.Warn("snapshots reference chunks the store doesn't have", "missing", rep.MissingChunks)
	}
	var flagged []index.Entry
	use := map[uint32]*segUse{}
	count := func(e index.Entry, needed bool) {
		u := use[e.Loc.Segment]
		if u == nil {
			u = &segUse{}
			use[e.Loc.Segment] = u
		}
		u.entries++
		if needed {
			u.live += int64(e.Loc.Length) + RecordHeader
		}
	}
	s.idx.Each(func(e index.Entry, _ index.Flags) {
		_, needed := live[e.FP]
		if !needed {
			flagged = append(flagged, e)
		}
		count(e, needed)
	})
	live = nil // free it before the long part
	rep.Flagged = len(flagged)

	// choose measures every segment before the given one and returns those with
	// enough garbage. Garbage is what the index doesn't use: flagged chunks,
	// second copies, and records of batches that never finished.
	var before uint32
	choose := func() ([]segment.SegmentInfo, error) {
		segs, err := s.log.Segments()
		if err != nil {
			return nil, err
		}
		rep.Segments, rep.LiveBytes, rep.GarbageBytes = 0, 0, 0
		var chosen []segment.SegmentInfo
		for _, sg := range segs {
			if sg.Size == 0 || (before != 0 && sg.ID >= before) {
				continue
			}
			var used int64
			if u := use[sg.ID]; u != nil {
				used = u.live
			}
			dead := max(0, sg.Size-used)
			rep.Segments++
			rep.LiveBytes += used
			rep.GarbageBytes += dead
			if dead > 0 && float64(dead)/float64(sg.Size) >= opt.MinGarbage {
				chosen = append(chosen, sg)
			}
		}
		return chosen, nil
	}
	report := func(msg string, more ...any) {
		rep.Took = time.Since(start)
		logger.Info(msg, append([]any{"live_chunks", rep.LiveChunks, "segments", rep.Segments, "live_bytes", rep.LiveBytes,
			"garbage_bytes", rep.GarbageBytes, "compacted", rep.Compacted, "copied_bytes", rep.CopiedBytes,
			"freed_bytes", rep.FreedBytes, "index_dropped", rep.IndexDropped, "flagged", rep.Flagged,
			"rescued", rep.Rescued, "waited", rep.Waited, "took", rep.Took}, more...)...)
	}

	chosen, err := choose()
	if err != nil {
		return rep, err
	}
	if opt.DryRun {
		for _, sg := range chosen {
			rep.Compacted++
			rep.FreedBytes += sg.Size
			if u := use[sg.ID]; u != nil {
				rep.CopiedBytes += u.live
			}
		}
		report("gc dry run")
		return rep, nil
	}
	if len(chosen) == 0 {
		// Nothing to do, so write nothing: no flags, no seal, no checkpoint.
		report("gc: nothing worth compacting", "min_garbage", opt.MinGarbage)
		return rep, nil
	}

	s.idx.MarkPrunable(flagged)
	defer func() { s.idx.Unmark(flagged) }() // whatever wasn't swept is live again; does nothing after success
	if err := s.hook("flagged"); err != nil {
		return rep, err
	}
	// Only segments that nobody appends to any more can be deleted. Sealing
	// must come before looking at the sessions: then every record in the older
	// segments belongs to a session we wait for.
	for _, sg := range chosen {
		if sg.Active {
			if err := s.log.Seal(); err != nil {
				return rep, err
			}
		}
	}
	before = s.log.End().Segment

	// 2. wait for whoever may have looked before the flags were set
	waitStart := time.Now()
	if waitFor := s.running(); len(waitFor) > 0 && !gcNoWait {
		logger.Info("gc waiting", "jobs", len(waitFor))
		for _, x := range waitFor {
			select {
			case <-x.done:
			case <-ctx.Done():
				return rep, ctx.Err()
			}
		}
		rep.Waited = time.Since(waitStart)
	}
	if err := s.hook("waited"); err != nil {
		return rep, err
	}

	// 3. what they saved is needed
	fresh, err := mark()
	if err != nil {
		return rep, err
	}
	if len(fresh) > 0 {
		var back []index.Entry
		for _, e := range flagged {
			if _, ok := fresh[e.FP]; ok {
				back = append(back, e)
			}
		}
		s.idx.Unmark(back)
	}

	// 4. choose for good, then claim
	clear(use)
	stillFlagged := 0
	s.idx.Each(func(e index.Entry, f index.Flags) {
		if f != 0 {
			stillFlagged++
		}
		count(e, f == 0)
	})
	rep.Rescued = rep.Flagged - stillFlagged
	if chosen, err = choose(); err != nil {
		return rep, err
	}
	picked := map[uint32]bool{}
	for _, sg := range chosen {
		picked[sg.ID] = true
	}
	var want, leave []index.Entry
	for _, e := range flagged {
		if picked[e.Loc.Segment] {
			want = append(want, e)
		} else {
			leave = append(leave, e)
		}
	}
	s.idx.Unmark(leave)
	claimed := s.idx.Claim(want)
	claimedIn := map[uint32]int{}
	for _, e := range claimed {
		claimedIn[e.Loc.Segment]++
	}
	if err := s.hook("claimed"); err != nil {
		return rep, err
	}
	if len(chosen) == 0 {
		report("gc: nothing worth compacting", "min_garbage", opt.MinGarbage)
		return rep, nil
	}

	// 5. copy live records out. From here on no entry can start or stop
	// pointing into the chosen segments: what is in use was counted above, what
	// was prunable is claimed, and new records go elsewhere.
	logger.Info("gc compacting", "segments", len(chosen), "claimed", len(claimed))
	var moves []move
	var buf []byte
	for _, sg := range chosen {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		copied := 0
		var damage error
		buf, err = s.log.CheckSegment(sg.ID, buf, func(loc segment.Location, fp segment.Fingerprint, data []byte, err error) error {
			if err != nil {
				damage = err // fine if nothing points into it: checked below
				return nil
			}
			if cur, ok := s.idx.Get(fp); !ok || cur != loc {
				return nil // claimed, or a copy nobody uses
			}
			if Fingerprint(data) != fp {
				return fmt.Errorf("%w at %+v", segment.ErrCorrupt, loc)
			}
			nl, err := s.log.Append(fp, data)
			if err != nil {
				return err
			}
			moves = append(moves, move{fp, loc, nl})
			copied++
			rep.CopiedBytes += int64(len(data)) + RecordHeader
			return nil
		})
		if err != nil {
			return rep, fmt.Errorf("gc: segment %d, nothing deleted: %w", sg.ID, err)
		}
		if damage != nil && rep.MissingChunks > 0 {
			// The missing chunks may be the damaged ones. Until a new backup has
			// stored them again, these bytes are all that is left of them.
			return rep, fmt.Errorf("gc: segment %d is damaged and snapshots miss %d chunks, nothing deleted: back up again, or forget those snapshots: %w",
				sg.ID, rep.MissingChunks, damage)
		}
		inUse := -claimedIn[sg.ID]
		if u := use[sg.ID]; u != nil {
			inUse += u.entries
		}
		if copied != inUse {
			if damage != nil {
				return rep, fmt.Errorf("gc: segment %d, nothing deleted: %w", sg.ID, damage)
			}
			return rep, fmt.Errorf("gc: segment %d, nothing deleted: the index uses %d of its records, but %d were found", sg.ID, inUse, copied)
		}
	}
	if err := s.log.Sync(); err != nil { // durable before anything points at them
		return rep, err
	}
	if err := s.hook("copied"); err != nil {
		return rep, err
	}
	for _, m := range moves {
		if !s.idx.Replace(m.fp, m.old, m.new) {
			return rep, fmt.Errorf("gc: index changed under us for %x", m.fp[:6])
		}
	}
	rep.IndexDropped = s.idx.Sweep(claimed)
	if err := s.hook("repointed"); err != nil {
		return rep, err
	}
	if _, err := s.Checkpoint(); err != nil { // saved before the old data goes
		return rep, err
	}
	if err := s.hook("checkpointed"); err != nil {
		return rep, err
	}
	for _, sg := range chosen {
		if err := s.log.Remove(sg.ID); err != nil {
			return rep, err
		}
		rep.Compacted++
		rep.FreedBytes += sg.Size
	}
	report("gc finished")
	return rep, nil
}
