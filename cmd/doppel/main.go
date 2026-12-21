// Command doppel stores files as deduplicated chunks and inspects the store.
//
//	doppel ingest -store DIR [-workers N] [-min 4 -avg 16 -max 128] PATH
//	doppel stats  -store DIR
//	doppel verify -store DIR
//
// Logging (all commands): -log-level debug|info|warn|error, -log-format
// text|json, -log-file PATH. Logs go to stderr by default; the final report
// goes to stdout. At debug level every file and every batch is logged.
//
// Profiling (all commands): -cpuprofile, -memprofile, -blockprofile,
// -mutexprofile, -trace FILE, or -pprof-addr localhost:6060 for live
// profiles. Progress logs include heap, GC and goroutine numbers.
//
// ingest writes real data: a folder with 50% duplicate content needs about
// half its size free in DIR. Start with a small folder.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"sort"
	"sync/atomic"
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

// logFlags are shared by every command.
type logFlags struct {
	level, format, file string
}

func addLogFlags(fl *flag.FlagSet) *logFlags {
	lf := &logFlags{}
	fl.StringVar(&lf.level, "log-level", "info", "debug, info, warn or error")
	fl.StringVar(&lf.format, "log-format", "text", "text or json")
	fl.StringVar(&lf.file, "log-file", "", "write logs here instead of stderr")
	return lf
}

// newLogger builds the logger. Every record carries run_id, so the lines of
// one run can be pulled out of a shared log file: the simplest form of a
// trace ID.
func (lf *logFlags) newLogger(stderr io.Writer, cmd string) (*slog.Logger, func(), error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(lf.level)); err != nil {
		return nil, nil, fmt.Errorf("bad -log-level %q", lf.level)
	}
	w, closeFn := stderr, func() {}
	if lf.file != "" {
		f, err := os.OpenFile(lf.file, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return nil, nil, err
		}
		w, closeFn = f, func() { f.Close() }
	}
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	switch lf.format {
	case "text":
		h = slog.NewTextHandler(w, opts)
	case "json":
		h = slog.NewJSONHandler(w, opts)
	default:
		closeFn()
		return nil, nil, fmt.Errorf("bad -log-format %q", lf.format)
	}
	id := make([]byte, 4)
	rand.Read(id)
	return slog.New(h).With("run_id", hex.EncodeToString(id), "cmd", cmd), closeFn, nil
}

// openStore opens the store and prints how the index was rebuilt.
func openStore(dir string, logger *slog.Logger, stdout io.Writer) (*store.Store, error) {
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	s, rep, err := store.Open(dir, store.Options{Logger: logger})
	if err != nil {
		return nil, err
	}
	var after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&after)
	fmt.Fprintf(stdout, "opened %s in %s: checkpoint %s, %d entries from it, %d log records replayed\n",
		dir, rep.Took.Round(time.Millisecond), rep.Checkpoint, rep.FromCkpt, rep.Replayed)
	if rep.Entries > 0 && after.HeapAlloc > before.HeapAlloc {
		mem := int64(after.HeapAlloc - before.HeapAlloc)
		fmt.Fprintf(stdout, "index: %d entries, %s in memory (%.0f bytes/entry)\n", rep.Entries,
			units.Bytes(mem), float64(mem)/float64(rep.Entries))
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

// stages is where one file's time went. Summed over all files it answers
// "what is this run waiting on?"
type stages struct {
	Open, Read, Hash, Index, Append, Fsync, Check time.Duration
}

func (a *stages) add(b stages) {
	a.Open += b.Open
	a.Read += b.Read
	a.Hash += b.Hash
	a.Index += b.Index
	a.Append += b.Append
	a.Fsync += b.Fsync
	a.Check += b.Check
}

func (a stages) total() time.Duration {
	return a.Open + a.Read + a.Hash + a.Index + a.Append + a.Fsync + a.Check
}

type stageRow struct {
	name string
	d    time.Duration
}

func (a stages) rows() []stageRow {
	return []stageRow{
		{"open file (open + fstat)", a.Open},
		{"read + chunk (FastCDC)", a.Read},
		{"hash (SHA-256)", a.Hash},
		{"index lookup", a.Index},
		{"append to log", a.Append},
		{"fsync wait", a.Fsync},
		{"change check (fstat)", a.Check},
	}
}

type fileResult struct {
	path                    string
	bytes                   int64
	chunks, newChunks, dups int
	orphans                 int
	newBytes                int64
	t                       stages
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
	every := fl.Duration("progress", 5*time.Second, "log progress this often (0 = off)")
	slow := fl.Duration("slow", time.Second, "warn about any file slower than this (0 = off)")
	lf := addLogFlags(fl)
	pf := addProfFlags(fl)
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
	logger, closeLog, err := lf.newLogger(stderr, "ingest")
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
	defer stopProf() // runs before closeLog, so "profile written" lines are logged
	nw := pool.Size(*workers)
	logger.Info("ingest started", "store", *dir, "path", fl.Arg(0), "workers", nw,
		"chunk_kib", fmt.Sprintf("%d/%d/%d", *minK, *avgK, *maxK))

	s, err := openStore(*dir, logger, stdout)
	if err != nil {
		logger.Error("open failed", "err", err)
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}

	walkStart := time.Now()
	walk, err := scan.Walk(fl.Arg(0), scan.Options{MinSize: 1})
	if err != nil {
		s.Close()
		logger.Error("walk failed", "err", err)
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	var totalBytes int64
	for _, f := range walk.Files {
		totalBytes += f.Size
	}
	logger.Info("walk done", "files", len(walk.Files), "bytes", totalBytes, "hardlinks_skipped", len(walk.Hardlinks),
		"walk_errors", len(walk.Errors), "took", time.Since(walkStart).Round(time.Millisecond))
	for _, e := range walk.Errors {
		logger.Warn("walk error", "err", e)
	}

	// Progress counters: written by the collector, read by the ticker.
	var doneFiles, doneBytes, doneNew atomic.Int64
	start := time.Now()
	stopProgress := make(chan struct{})
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		if *every <= 0 {
			return
		}
		t := time.NewTicker(*every)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				files, b := doneFiles.Load(), doneBytes.Load()
				secs := time.Since(start).Seconds()
				pct := 0.0
				if totalBytes > 0 {
					pct = 100 * float64(b) / float64(totalBytes)
				}
				attrs := []any{"files", fmt.Sprintf("%d/%d", files, len(walk.Files)),
					"read", units.Bytes(b), "done_pct", fmt.Sprintf("%.1f", pct),
					"mb_per_s", fmt.Sprintf("%.0f", float64(b)/secs/1e6),
					"new_bytes", units.Bytes(doneNew.Load()), "orphans", s.Stats().Orphans}
				logger.Info("progress", append(attrs, runtimeAttrs()...)...)
			case <-stopProgress:
				return
			}
		}
	}()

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
		total.t.add(r.t)
		ft := r.t.total()
		switch {
		case errors.Is(r.err, scan.ErrChanged):
			changed++ // its chunks are stored and valid; the file just isn't a consistent copy
			logger.Warn("file changed while reading", "path", r.path)
		case r.err != nil:
			if !errors.Is(r.err, context.Canceled) {
				errs = append(errs, fmt.Errorf("%s: %w", r.path, r.err))
				logger.Error("file failed", "path", r.path, "err", r.err)
			}
			return
		}
		level := slog.LevelDebug
		if *slow > 0 && ft >= *slow {
			level = slog.LevelWarn
		}
		if logger.Enabled(ctx, level) { // build the attributes only when they'll be printed
			msg := "file"
			if level == slog.LevelWarn {
				msg = "slow file"
			}
			logger.Log(ctx, level, msg, "path", r.path, "bytes", r.bytes, "chunks", r.chunks,
				"new", r.newChunks, "dups", r.dups, "took", ft, "open", r.t.Open, "read", r.t.Read,
				"hash", r.t.Hash, "fsync", r.t.Fsync)
		}
		files++
		total.bytes += r.bytes
		total.chunks += r.chunks
		total.newChunks += r.newChunks
		total.dups += r.dups
		total.newBytes += r.newBytes
		total.orphans += r.orphans
		doneFiles.Add(1)
		doneBytes.Add(r.bytes)
		doneNew.Add(r.newBytes)
	}
	runErr := pool.Run(ctx, walk.Files, nw, newWorker, collect)
	elapsed := time.Since(start)
	close(stopProgress)
	<-progressDone

	st := s.Stats()
	closeErr := s.Close() // writes the checkpoint

	fmt.Fprintf(stdout, "\ningested %d files, %s in %s (%.0f MB/s)\n", files, units.Bytes(total.bytes),
		elapsed.Round(time.Millisecond), float64(total.bytes)/elapsed.Seconds()/1e6)
	fmt.Fprintf(stdout, "chunks:  %d total, %d new, %d already stored (FastCDC %d/%d/%d KiB)\n",
		total.chunks, total.newChunks, total.dups, *minK, *avgK, *maxK)
	if total.bytes > 0 {
		fmt.Fprintf(stdout, "written: %s new data, %.1f%% of the input saved by dedupe\n",
			units.Bytes(total.newBytes), 100*(1-float64(total.newBytes)/float64(total.bytes)))
	}
	fmt.Fprintf(stdout, "fsyncs:  %d, orphans: %d, store now holds %d chunks\n",
		st.Log.Syncs, st.Orphans, st.Entries)
	if changed > 0 {
		fmt.Fprintf(stdout, "changed during ingest: %d files\n", changed)
	}
	printStages(stdout, total.t, elapsed, nw, files)

	logger.Info("ingest finished", append([]any{"files", files, "bytes", total.bytes, "new_bytes", total.newBytes,
		"new_chunks", total.newChunks, "dup_chunks", total.dups, "orphans", st.Orphans,
		"fsyncs", st.Log.Syncs, "errors", len(errs), "took", elapsed.Round(time.Millisecond)}, runtimeAttrs()...)...)
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(stderr, "doppel: interrupted; everything reported above is durable")
		return 130
	case runErr != nil || closeErr != nil:
		fmt.Fprintf(stderr, "doppel: %v\n", errors.Join(runErr, closeErr))
		return 1
	case len(errs) > 0:
		return 1
	}
	return 0
}

// printStages shows where worker time went. Times are summed over all
// workers, so they add up to at most workers × wall time; the shares are what
// matter. Whatever is left over is time workers spent waiting for work.
func printStages(w io.Writer, t stages, wall time.Duration, workers, files int) {
	sum := t.total()
	if sum <= 0 || files == 0 {
		return
	}
	capacity := time.Duration(workers) * wall
	fmt.Fprintf(w, "\nwhere the time went (%d workers × %s wall = %s of worker time):\n",
		workers, wall.Round(time.Millisecond), capacity.Round(time.Millisecond))
	rows := t.rows()
	if idle := capacity - sum; idle > 0 {
		rows = append(rows, stageRow{"idle (no file to work on)", idle})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].d > rows[j].d })
	for _, r := range rows {
		fmt.Fprintf(w, "  %-27s %10s  %5.1f%%  %7.0f µs/file\n", r.name, r.d.Round(time.Millisecond),
			100*float64(r.d)/float64(capacity), float64(r.d.Microseconds())/float64(files))
	}
}

// ingestFile chunks one file into one batch: one fsync per file, not per chunk.
func ingestFile(ctx context.Context, s *store.Store, sp *chunk.Splitter, f scan.File) fileResult {
	r := fileResult{path: f.Path}
	t0 := time.Now()
	in, err := scan.OpenStable(f)
	r.t.Open = time.Since(t0)
	if err != nil {
		r.err = err
		return r
	}
	defer in.Close()
	b := s.NewBatch()
	t1 := time.Now()
	r.bytes, r.err = sp.Split(in, func(c chunk.Chunk) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, _, err := b.Add(c.Data)
		return err
	})
	split := time.Since(t1)
	if err := b.Commit(); r.err == nil {
		r.err = err
	}
	r.chunks, r.newChunks, r.dups, r.newBytes, r.orphans = b.Chunks, b.New, b.Dups, b.NewBytes, b.Orphans
	r.t.Hash, r.t.Index, r.t.Append, r.t.Fsync = b.HashTime, b.IndexTime, b.AppendTime, b.SyncTime
	r.t.Read = split - b.HashTime - b.IndexTime - b.AppendTime // what Split spent outside our callback
	if r.err == nil {
		t2 := time.Now()
		r.err = in.Check(r.bytes)
		r.t.Check = time.Since(t2)
	}
	return r
}

func stats(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("stats", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder")
	lf := addLogFlags(fl)
	pf := addProfFlags(fl)
	if err := fl.Parse(args); err != nil || *dir == "" {
		fmt.Fprintln(stderr, "usage: doppel stats -store DIR")
		return 2
	}
	logger, closeLog, err := lf.newLogger(stderr, "stats")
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
	s, err := openStore(*dir, logger, stdout)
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
	lf := addLogFlags(fl)
	pf := addProfFlags(fl)
	if err := fl.Parse(args); err != nil || *dir == "" {
		fmt.Fprintln(stderr, "usage: doppel verify -store DIR")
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
	s, err := openStore(*dir, logger, stdout)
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
			logger.Error("bad record", "segment", loc.Segment, "offset", loc.Offset, "err", err)
			fmt.Fprintf(stdout, "BAD record at segment %d offset %d\n", loc.Segment, loc.Offset)
			return nil
		}
		if _, ok := s.Lookup(fp); !ok {
			unindexed++ // data with no pointer: must never happen after Open
			logger.Error("record not in index", "segment", loc.Segment, "offset", loc.Offset)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "verified %d records in %s: %d bad, %d not in the index\n",
		records, time.Since(start).Round(time.Millisecond), bad, unindexed)
	logger.Info("verify finished", "records", records, "bad", bad, "unindexed", unindexed)
	if bad > 0 || unindexed > 0 {
		return 1
	}
	return 0
}
