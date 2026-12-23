package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/vinaysinghts/doppel/internal/pool"
	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
	"github.com/vinaysinghts/doppel/internal/units"
)

// maxShown is how many damaged records are listed one by one.
const maxShown = 20

// segCheck is what checking one segment found.
type segCheck struct {
	id           uint32
	offsets      []int64 // of intact records, ascending
	bytes        int64
	damage       []error
	garbage      int
	garbageBytes int64
	fatal        error // canceled
}

// verify checks a store in two steps: every record is intact, and every
// snapshot can be restored from intact records.
func verify(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("verify", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder")
	workers := fl.Int("workers", 0, "segments checked at once (0 = one per CPU)")
	lf := addLogFlags(fl)
	pf := addProfFlags(fl)
	if err := fl.Parse(args); err != nil || *dir == "" {
		fmt.Fprintln(stderr, "usage: doppel verify -store DIR [-workers N]")
		return 2
	}
	logger, closeLog, err := lf.newLogger(stderr, "verify")
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 2
	}
	defer closeLog()
	stopProf, err := pf.start(logger)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: profiling: %v\n", err)
		return 2
	}
	defer stopProf()
	s, err := openExisting(ctx, *dir, shared.Alone, logger, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer s.Close()
	start := time.Now()

	// What the snapshots need. An unreadable one is lost, however good its
	// chunks are; go on, and report it with the rest.
	live, nsnap, liveErr := snapshot.LiveSet(s.Store, *dir)
	marked := time.Since(start)

	// 1. Every record is intact: its checksum, and a fresh hash of its data.
	// The checksum alone would miss a chunk stored under the wrong name.
	segs, err := s.Segments()
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	newWorker := func() func(context.Context, segment.SegmentInfo) segCheck {
		var buf []byte
		return func(ctx context.Context, sg segment.SegmentInfo) segCheck {
			c := segCheck{id: sg.ID}
			var err error
			buf, err = s.CheckSegment(sg.ID, buf, func(loc segment.Location, fp segment.Fingerprint, data []byte, err error) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err == nil && store.Fingerprint(data) != fp {
					err = fmt.Errorf("segment %d offset %d: data doesn't match its fingerprint", loc.Segment, loc.Offset)
				}
				if err != nil {
					c.damage = append(c.damage, err)
					return nil
				}
				c.offsets = append(c.offsets, loc.Offset)
				c.bytes += int64(loc.Length)
				_, needed := live[fp]
				if cur, ok := s.Lookup(fp); !needed || !ok || cur != loc {
					c.garbage++ // no snapshot uses it, or a second copy: GC's job, not damage
					c.garbageBytes += int64(loc.Length)
				}
				return nil
			})
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				c.fatal = err
			} else if err != nil { // can't read on; what's lost shows up as missing below
				c.damage = append(c.damage, err)
			}
			return c
		}
	}
	intact := map[uint32][]int64{}
	var records, bad, garbage int
	var allBytes, garbageBytes int64
	err = pool.Run(ctx, segs, *workers, newWorker, func(c segCheck) {
		intact[c.id] = c.offsets
		records += len(c.offsets) + len(c.damage)
		allBytes += c.bytes
		garbage += c.garbage
		garbageBytes += c.garbageBytes
		for _, e := range c.damage {
			if bad++; bad <= maxShown {
				logger.Error("bad record", "err", e)
				fmt.Fprintf(stdout, "BAD %v\n", e)
			}
		}
	})
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	if bad > maxShown {
		fmt.Fprintf(stdout, "... and %d more bad records\n", bad-maxShown)
	}
	took := time.Since(start) - marked
	logger.Info("records checked", "segments", len(segs), "records", records, "bytes", allBytes, "bad", bad,
		"workers", pool.Size(*workers), "took", took.Round(time.Millisecond))
	fmt.Fprintf(stdout, "read %s in %s (%s/s), %d workers\n", units.Bytes(allBytes), took.Round(time.Millisecond),
		units.Bytes(int64(float64(allBytes)/max(took.Seconds(), 1e-9))), pool.Size(*workers))

	// 2. Every snapshot is restorable: its file list read back above, and every
	// chunk in it is indexed at a record that was found intact.
	if liveErr != nil {
		// Count it, so that the damage alert fires.
		fmt.Fprintf(stdout, "BAD snapshot: %v\n", liveErr)
		logger.Error("verify finished", "records", records, "bad", bad+1, "missing", 0, "garbage", garbage, "err", liveErr)
		return 1
	}
	var missing int
	for fp := range live {
		loc, ok := s.Lookup(fp)
		if ok {
			_, ok = slices.BinarySearch(intact[loc.Segment], loc.Offset)
		}
		if !ok {
			missing++
		}
	}
	total := time.Since(start)
	fmt.Fprintf(stdout, "verified %d records in %s: %d bad; %d snapshots need %d chunks, %d missing\n",
		records, total.Round(time.Millisecond), bad, nsnap, len(live), missing)
	if missing > 0 {
		fmt.Fprintln(stdout, "missing chunks mean some files can't be restored completely; the other files still can")
	}
	if garbage > 0 {
		fmt.Fprintf(stdout, "garbage: %d records, %s (%.1f%% of the store): harmless; doppel gc reclaims it where a segment has enough of it\n",
			garbage, units.Bytes(garbageBytes), 100*float64(garbageBytes)/float64(max(allBytes, 1)))
	}
	logger.Info("verify finished", "records", records, "bad", bad, "snapshots", nsnap, "missing", missing, "garbage", garbage,
		"took", total.Round(time.Millisecond), "snapshot_check", (total - took).Round(time.Millisecond))
	if bad > 0 || missing > 0 {
		return 1
	}
	return 0
}
