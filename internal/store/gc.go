package store

import (
	"fmt"
	"log/slog"
	"time"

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
	LiveChunks    int   // fingerprints the snapshots reference
	Segments      int   // segments examined
	LiveBytes     int64 // record bytes still needed
	GarbageBytes  int64 // record bytes nothing needs: unreferenced chunks and orphan copies
	Compacted     int   // segments rewritten or dropped
	CopiedBytes   int64 // live bytes moved out of compacted segments
	FreedBytes    int64 // segment file bytes deleted
	IndexDropped  int   // index entries removed (chunks no snapshot uses)
	MissingChunks int   // referenced by a snapshot but not in the store: damage, reported
	Took          time.Duration
}

// gcHook lets tests crash GC between steps. nil in production.
var gcHook func(step string) error

func (s *Store) hook(step string) error {
	if gcHook != nil {
		return gcHook(step)
	}
	return nil
}

type move struct {
	fp       segment.Fingerprint
	old, new segment.Location
}

// GC removes chunks that no snapshot references (mark and sweep).
//
// live is the mark: every fingerprint any snapshot needs, file data and
// manifests alike. The caller must build it from ALL snapshots; a chunk left
// out is deleted. The store lock keeps ingest out while GC runs, so nothing
// can dedupe against a chunk GC is about to drop.
//
// Crash safety, step by step:
//  0. if the active segment was chosen, seal it (it can't be deleted otherwise)
//  1. copy live records out of the chosen segments (appended, like new data)
//  2. fsync                       — crash before here: copies are orphans
//  3. repoint the index; drop entries for unreferenced chunks
//  4. write a checkpoint          — crash before here: old segments still
//     exist and a replay finds the old copies first; nothing is lost
//  5. delete the old segments     — crash during: leftovers are all garbage,
//     the next GC removes them
//
// At no point does the index point at data that isn't on disk.
func (s *Store) GC(live map[segment.Fingerprint]struct{}, opt GCOptions) (GCReport, error) {
	start := time.Now()
	rep := GCReport{LiveChunks: len(live)}
	logger := opt.Logger
	if logger == nil {
		logger = s.logger
	}
	s.barrier.Lock() // no batch in flight while we move things
	defer s.barrier.Unlock()

	segs, err := s.log.Segments()
	if err != nil {
		return rep, err
	}
	type segStat struct {
		id               uint32
		active           bool
		size, live, dead int64
		liveRecs         []segment.Location
		liveFPs          []segment.Fingerprint
	}
	var stats []segStat
	for _, sg := range segs {
		if sg.Size == 0 {
			continue
		}
		st := segStat{id: sg.ID, active: sg.Active, size: sg.Size}
		scan := func(fn func(segment.Location, segment.Fingerprint) error) error {
			if sg.Active { // measured like the others; sealed below only if chosen
				return s.log.ScanFrom(segment.Position{Segment: sg.ID}, fn)
			}
			return s.log.ScanSegment(sg.ID, fn)
		}
		err := scan(func(loc segment.Location, fp segment.Fingerprint) error {
			n := int64(loc.Length) + 44 // + record header
			cur, indexed := s.idx.Get(fp)
			_, needed := live[fp]
			if needed && indexed && cur == loc {
				st.live += n
				st.liveRecs = append(st.liveRecs, loc)
				st.liveFPs = append(st.liveFPs, fp)
			} else {
				st.dead += n // unreferenced, or an orphan copy the index doesn't point at
			}
			return nil
		})
		if err != nil {
			return rep, fmt.Errorf("gc: scan segment %d: %w", sg.ID, err)
		}
		rep.Segments++
		rep.LiveBytes += st.live
		rep.GarbageBytes += st.dead
		stats = append(stats, st)
	}

	// Index entries for chunks no snapshot uses, anywhere (including the
	// active segment): dropped so a future ingest can't dedupe against data
	// that may be compacted away.
	var drop []segment.Fingerprint
	for _, e := range s.idx.Entries() {
		if _, needed := live[e.FP]; !needed {
			drop = append(drop, e.FP)
		}
	}
	rep.IndexDropped = len(drop)
	for fp := range live {
		if _, ok := s.idx.Get(fp); !ok {
			rep.MissingChunks++ // GC can't make this worse, but someone must know
		}
	}
	if rep.MissingChunks > 0 {
		logger.Warn("snapshots reference chunks the store doesn't have", "missing", rep.MissingChunks)
	}

	var chosen []segStat
	for _, st := range stats {
		if st.size > 0 && float64(st.dead)/float64(st.live+st.dead) >= opt.MinGarbage && st.dead > 0 {
			chosen = append(chosen, st)
		}
	}
	if opt.DryRun {
		for _, st := range chosen {
			rep.Compacted++
			rep.CopiedBytes += st.live
			rep.FreedBytes += st.size
		}
		rep.Took = time.Since(start)
		logger.Info("gc dry run", "segments", rep.Segments, "live_bytes", rep.LiveBytes,
			"garbage_bytes", rep.GarbageBytes, "compacted", rep.Compacted, "copied_bytes", rep.CopiedBytes,
			"freed_bytes", rep.FreedBytes, "took", rep.Took)
		return rep, nil
	}

	if len(chosen) == 0 && len(drop) == 0 {
		// Nothing to do, so write nothing: no seal, no checkpoint.
		rep.Took = time.Since(start)
		logger.Info("gc: nothing worth compacting", "segments", rep.Segments, "live_bytes", rep.LiveBytes,
			"garbage_bytes", rep.GarbageBytes, "min_garbage", opt.MinGarbage, "took", rep.Took)
		return rep, nil
	}

	// 0. the active segment can be compacted only once it is sealed
	for _, st := range chosen {
		if st.active {
			if err := s.log.Seal(); err != nil {
				return rep, err
			}
		}
	}

	// 1. copy live records out
	var moves []move
	for _, st := range chosen {
		for i, loc := range st.liveRecs {
			fp, data, err := s.log.Read(loc)
			if err != nil {
				return rep, fmt.Errorf("gc: read %+v: %w", loc, err)
			}
			if fp != st.liveFPs[i] || Fingerprint(data) != fp {
				return rep, fmt.Errorf("gc: %w at %+v: refusing to copy a damaged chunk", segment.ErrCorrupt, loc)
			}
			nl, err := s.log.Append(fp, data)
			if err != nil {
				return rep, err
			}
			moves = append(moves, move{fp, loc, nl})
			rep.CopiedBytes += int64(len(data)) + 44
		}
	}
	if err := s.hook("copied"); err != nil {
		return rep, err
	}
	// 2. make the copies durable before anything points at them
	if err := s.log.Sync(); err != nil {
		return rep, err
	}
	// 3. repoint, then drop unreferenced entries
	for _, m := range moves {
		if !s.idx.Replace(m.fp, m.old, m.new) {
			return rep, fmt.Errorf("gc: index changed under us for %x", m.fp[:6])
		}
	}
	for _, fp := range drop {
		s.idx.Delete(fp)
	}
	if err := s.hook("repointed"); err != nil {
		return rep, err
	}
	// 4. checkpoint the new index before the old data goes
	if _, err := s.checkpointHeld(); err != nil {
		return rep, err
	}
	if err := s.hook("checkpointed"); err != nil {
		return rep, err
	}
	// 5. delete the old segments
	for _, st := range chosen {
		if err := s.log.Remove(st.id); err != nil {
			return rep, err
		}
		rep.Compacted++
		rep.FreedBytes += st.size
	}
	rep.Took = time.Since(start)
	logger.Info("gc finished", "live_chunks", rep.LiveChunks, "live_bytes", rep.LiveBytes, "segments", rep.Segments,
		"garbage_bytes", rep.GarbageBytes, "compacted", rep.Compacted, "copied_bytes", rep.CopiedBytes,
		"freed_bytes", rep.FreedBytes, "index_dropped", rep.IndexDropped, "took", rep.Took)
	return rep, nil
}
