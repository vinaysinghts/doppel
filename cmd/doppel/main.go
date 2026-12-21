// Command doppel stores files as deduplicated chunks and inspects the store.
//
//	doppel ingest -store DIR [-workers N] [-min 4 -avg 16 -max 128] PATH
//	doppel stats  -store DIR
//	doppel verify -store DIR
//
// ingest writes real data: a folder with 50% duplicate content needs about
// half its size free in DIR. Start with a small folder.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"time"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/pool"
	"github.com/vinaysinghts/doppel/internal/scan"
	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/store"
	"github.com/vinaysinghts/doppel/internal/units"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: doppel ingest|stats|verify -store DIR [flags]")
		return 2
	}
	switch args[0] {
	case "ingest":
		return ingest(ctx, args[1:], stdout, stderr)
	case "stats":
		return stats(args[1:], stdout, stderr)
	case "verify":
		return verify(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "doppel: unknown command %q\n", args[0])
		return 2
	}
}

// openStore opens the store and prints how the index was rebuilt.
func openStore(dir string, stdout io.Writer) (*store.Store, error) {
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	s, rep, err := store.Open(dir, store.Options{})
	if err != nil {
		return nil, err
	}
	var after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&after)
	fmt.Fprintf(stdout, "opened %s in %s: checkpoint %s, %d entries from it, %d log records replayed\n",
		dir, rep.Took.Round(time.Millisecond), rep.Checkpoint, rep.FromCkpt, rep.Replayed)
	if rep.Entries > 0 && after.HeapAlloc > before.HeapAlloc {
		fmt.Fprintf(stdout, "index: %d entries, %s in memory (%.0f bytes/entry)\n", rep.Entries,
			units.Bytes(int64(after.HeapAlloc-before.HeapAlloc)), float64(after.HeapAlloc-before.HeapAlloc)/float64(rep.Entries))
	}
	if r := rep.Log; r.TruncatedBytes > 0 {
		fmt.Fprintf(stdout, "log recovery: cut %d bytes from the last segment", r.TruncatedBytes)
		if r.ValidAfterCut > 0 {
			fmt.Fprintf(stdout, " (WARNING: %d valid records after the cut, saved to %s)", r.ValidAfterCut, r.DroppedFile)
		}
		fmt.Fprintln(stdout)
	}
	return s, nil
}

type fileResult struct {
	path                    string
	bytes                   int64
	chunks, newChunks, dups int
	newBytes                int64
	err                     error
}

func ingest(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("ingest", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder (created if missing)")
	workers := fl.Int("workers", 0, "files processed at once (0 = one per CPU)")
	minK := fl.Int("min", 4, "FastCDC minimum chunk, KiB")
	avgK := fl.Int("avg", 16, "FastCDC target average chunk, KiB")
	maxK := fl.Int("max", 128, "FastCDC maximum chunk, KiB")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || fl.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: doppel ingest -store DIR [flags] PATH")
		return 2
	}
	params := chunk.Params{Min: *minK << 10, Avg: *avgK << 10, Max: *maxK << 10}
	if err := params.Validate(); err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 2
	}

	s, err := openStore(*dir, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	walk, err := scan.Walk(fl.Arg(0), scan.Options{MinSize: 1})
	if err != nil {
		s.Close()
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}

	start := time.Now()
	newWorker := func() func(context.Context, scan.File) fileResult {
		sp, _ := chunk.NewFastCDC(params) // validated above
		return func(ctx context.Context, f scan.File) fileResult {
			return ingestFile(ctx, s, sp, f)
		}
	}
	var files, changed int
	var total fileResult
	var errs []error
	collect := func(r fileResult) {
		switch {
		case errors.Is(r.err, scan.ErrChanged):
			changed++ // its chunks are stored and valid; the file just isn't a consistent copy
		case r.err != nil:
			if !errors.Is(r.err, context.Canceled) {
				errs = append(errs, fmt.Errorf("%s: %w", r.path, r.err))
			}
			return
		}
		files++
		total.bytes += r.bytes
		total.chunks += r.chunks
		total.newChunks += r.newChunks
		total.dups += r.dups
		total.newBytes += r.newBytes
	}
	runErr := pool.Run(ctx, walk.Files, *workers, newWorker, collect)
	elapsed := time.Since(start)

	n, ckErr := s.Checkpoint()
	st := s.Stats()
	closeErr := s.Close()

	fmt.Fprintf(stdout, "\ningested %d files, %s in %s (%.0f MB/s)\n", files, units.Bytes(total.bytes),
		elapsed.Round(time.Millisecond), float64(total.bytes)/elapsed.Seconds()/1e6)
	fmt.Fprintf(stdout, "chunks:  %d total, %d new, %d already stored (FastCDC %d/%d/%d KiB)\n",
		total.chunks, total.newChunks, total.dups, *minK, *avgK, *maxK)
	if total.bytes > 0 {
		fmt.Fprintf(stdout, "written: %s new data, %.1f%% of the input saved by dedupe\n",
			units.Bytes(total.newBytes), 100*(1-float64(total.newBytes)/float64(total.bytes)))
	}
	fmt.Fprintf(stdout, "fsyncs:  %d, orphans: %d, store now holds %d chunks (checkpoint: %d entries)\n",
		st.Log.Syncs, st.Orphans, st.Entries, n)
	if changed > 0 {
		fmt.Fprintf(stdout, "changed during ingest: %d files\n", changed)
	}
	for _, e := range errs {
		fmt.Fprintf(stderr, "error: %v\n", e)
	}
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(stderr, "doppel: interrupted; everything reported above is durable")
		return 130
	case runErr != nil || ckErr != nil || closeErr != nil:
		fmt.Fprintf(stderr, "doppel: %v\n", errors.Join(runErr, ckErr, closeErr))
		return 1
	case len(errs) > 0:
		return 1
	}
	return 0
}

// ingestFile chunks one file into one batch: one fsync per file, not per chunk.
func ingestFile(ctx context.Context, s *store.Store, sp *chunk.Splitter, f scan.File) fileResult {
	r := fileResult{path: f.Path}
	in, err := scan.OpenStable(f)
	if err != nil {
		r.err = err
		return r
	}
	defer in.Close()
	b := s.NewBatch()
	r.bytes, r.err = sp.Split(in, func(c chunk.Chunk) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, _, err := b.Add(c.Data)
		return err
	})
	if err := b.Commit(); r.err == nil {
		r.err = err
	}
	r.chunks, r.newChunks, r.dups, r.newBytes = b.Chunks, b.New, b.Dups, b.NewBytes
	if r.err == nil {
		r.err = in.Check(r.bytes)
	}
	return r
}

func stats(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("stats", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder")
	if err := fl.Parse(args); err != nil || *dir == "" {
		fmt.Fprintln(stderr, "usage: doppel stats -store DIR")
		return 2
	}
	s, err := openStore(*dir, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer s.Close()
	var records int
	var data int64
	segs := map[uint32]bool{}
	if err := s.Scan(func(loc segment.Location, _ segment.Fingerprint) error {
		records++
		data += int64(loc.Length)
		segs[loc.Segment] = true
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	st := s.Stats()
	fmt.Fprintf(stdout, "log: %d records in %d segments, %s of chunk data\n", records, len(segs), units.Bytes(data))
	fmt.Fprintf(stdout, "index: %d live chunks, %d orphan records (duplicates kept only in the log)\n",
		st.Entries, records-st.Entries)
	return 0
}

func verify(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("verify", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder")
	if err := fl.Parse(args); err != nil || *dir == "" {
		fmt.Fprintln(stderr, "usage: doppel verify -store DIR")
		return 2
	}
	s, err := openStore(*dir, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer s.Close()
	start := time.Now()
	var records, bad, unindexed int
	err = s.Scan(func(loc segment.Location, fp segment.Fingerprint) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		records++
		_, data, err := s.Read(loc)
		if err != nil || store.Fingerprint(data) != fp {
			bad++
			fmt.Fprintf(stdout, "BAD record at segment %d offset %d\n", loc.Segment, loc.Offset)
			return nil
		}
		if _, ok := s.Lookup(fp); !ok {
			unindexed++ // data with no pointer: must never happen after Open
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "verified %d records in %s: %d bad, %d not in the index\n",
		records, time.Since(start).Round(time.Millisecond), bad, unindexed)
	if bad > 0 || unindexed > 0 {
		return 1
	}
	return 0
}
