package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
	"github.com/vinaysinghts/doppel/internal/units"
)

// forget deletes snapshot files; their data stays until gc.
func forget(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("forget", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder")
	id := fl.String("snapshot", "", "forget this snapshot")
	keep := fl.Int("keep-last", 0, "forget all but the newest N snapshots of each root")
	dry := fl.Bool("dry-run", false, "show what would be forgotten")
	if err := fl.Parse(args); err != nil || *dir == "" || (*id == "") == (*keep <= 0) {
		fmt.Fprintln(stderr, "usage: doppel forget -store DIR (-snapshot ID | -keep-last N) [-dry-run]")
		return 2
	}
	all, err := snapshot.List(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	var ids []string
	if *id != "" {
		ids = []string{*id}
	} else {
		type folder struct{ client, root string }
		seen := map[folder]int{} // newest first
		for i := len(all) - 1; i >= 0; i-- {
			f := folder{all[i].Client, all[i].Root}
			seen[f]++
			if seen[f] > *keep {
				ids = append(ids, all[i].ID)
			}
		}
	}
	for _, x := range ids {
		fmt.Fprintf(stdout, "forget %s\n", x)
	}
	if *dry || len(ids) == 0 {
		fmt.Fprintf(stdout, "%d snapshots would be forgotten\n", len(ids))
		return 0
	}
	if err := snapshot.Forget(*dir, ids); err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "forgot %d snapshots; run doppel gc to free their space\n", len(ids))
	return 0
}

func gc(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("gc", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder")
	minGarbage := fl.Float64("min-garbage", 0.2, "compact a segment when at least this share of it is garbage")
	dry := fl.Bool("dry-run", false, "measure garbage, change nothing")
	lf := addLogFlags(fl)
	pf := addProfFlags(fl)
	if err := fl.Parse(args); err != nil || *dir == "" || *minGarbage < 0 || *minGarbage > 1 {
		fmt.Fprintln(stderr, "usage: doppel gc -store DIR [-min-garbage 0.2] [-dry-run]")
		return 2
	}
	logger, closeLog, err := lf.newLogger(stderr, "gc")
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

	s, err := openExisting(ctx, *dir, shared.Collect, logger, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer s.Close()

	mark, snapshotsSeen := snapshot.NewMarker(s.Store, *dir)
	rep, err := s.GC(ctx, mark, store.GCOptions{MinGarbage: *minGarbage, DryRun: *dry, Logger: logger})
	if ctx.Err() != nil && err != nil {
		fmt.Fprintln(stderr, "doppel: interrupted; nothing was deleted")
		return 130
	}
	if err != nil {
		fmt.Fprintf(stderr, "doppel: gc: %v\n", err)
		return 1
	}
	verb := "freed"
	if *dry {
		verb = "would free"
	}
	total := rep.LiveBytes + rep.GarbageBytes
	pct := 0.0
	if total > 0 {
		pct = 100 * float64(rep.GarbageBytes) / float64(total)
	}
	fmt.Fprintf(stdout, "mark: %d snapshots use %d chunks; %d others are prunable\n", snapshotsSeen(), rep.LiveChunks, rep.Flagged)
	if rep.Waited > 0 {
		fmt.Fprintf(stdout, "waited %s for jobs that were already running\n", rep.Waited.Round(time.Millisecond))
	}
	if rep.Rescued > 0 {
		fmt.Fprintf(stdout, "%d flagged chunks turned out to be in use by backups that ran meanwhile\n", rep.Rescued)
	}
	fmt.Fprintf(stdout, "segments: %d, %s live, %s garbage (%.1f%%)\n",
		rep.Segments, units.Bytes(rep.LiveBytes), units.Bytes(rep.GarbageBytes), pct)
	fmt.Fprintf(stdout, "compacted %d segments: copied %s live, %s %s\n",
		rep.Compacted, units.Bytes(rep.CopiedBytes), verb, units.Bytes(rep.FreedBytes-rep.CopiedBytes))
	if left := rep.GarbageBytes - (rep.FreedBytes - rep.CopiedBytes); left > 0 {
		fmt.Fprintf(stdout, "left in place: %s, in segments under the %.0f%% -min-garbage threshold\n", units.Bytes(left), 100**minGarbage)
	}
	fmt.Fprintf(stdout, "chunks deleted: %d\n", rep.IndexDropped)
	if rep.MissingChunks > 0 {
		fmt.Fprintf(stdout, "WARNING: snapshots reference %d chunks the store doesn't have; run doppel verify\n", rep.MissingChunks)
	}
	fmt.Fprintf(stdout, "took %s\n", rep.Took.Round(time.Millisecond))
	return 0
}
