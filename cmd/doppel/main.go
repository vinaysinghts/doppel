// Command doppel stores files as deduplicated chunks and inspects the store.
//
//	doppel ingest    -store DIR [-workers N] [-full] PATH
//	doppel restore   -store DIR [-snapshot ID] [-only PREFIX] -to DEST
//	doppel snapshots -store DIR
//	doppel forget    -store DIR (-snapshot ID | -keep-last N)
//	doppel gc        -store DIR [-min-garbage 0.2] [-dry-run]
//	doppel serve     [-addr 127.0.0.1:7420] [-store DIR]   web UI and /metrics
//	doppel stats     -store DIR
//	doppel verify    -store DIR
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
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"time"

	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/snapshot"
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
		fmt.Fprintln(stderr, "usage: doppel ingest|restore|snapshots|forget|gc|stats|verify|serve -store DIR [flags]")
		return 2
	}
	switch args[0] {
	case "ingest":
		return ingest(ctx, args[1:], stdout, stderr)
	case "stats":
		return stats(args[1:], stdout, stderr)
	case "verify":
		return verify(ctx, args[1:], stdout, stderr)
	case "restore":
		return restore(ctx, args[1:], stdout, stderr)
	case "snapshots":
		return snapshots(args[1:], stdout, stderr)
	case "forget":
		return forget(args[1:], stdout, stderr)
	case "gc":
		return gc(args[1:], stdout, stderr)
	case "serve":
		return serve(ctx, args[1:], stdout, stderr)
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
	s, rep, err := store.Open(dir, store.Options{Logger: logger,
		ObserveFsync: func(d time.Duration) { fsyncWait.Observe(d.Seconds()) }})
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

	// 1. Every record is intact: CRC and a fresh hash of its data.
	var records, bad, garbage int
	var allBytes, garbageBytes int64
	locs := map[segment.Location]bool{}
	err = s.Scan(func(loc segment.Location, fp segment.Fingerprint) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		records++
		allBytes += int64(loc.Length)
		_, data, err := s.Read(loc)
		if err != nil || store.Fingerprint(data) != fp {
			bad++
			logger.Error("bad record", "segment", loc.Segment, "offset", loc.Offset, "err", err)
			fmt.Fprintf(stdout, "BAD record at segment %d offset %d\n", loc.Segment, loc.Offset)
			return nil
		}
		locs[loc] = true
		if cur, ok := s.Lookup(fp); !ok || cur != loc {
			garbage++ // unreferenced or an orphan copy: GC's job, not damage
			garbageBytes += int64(loc.Length)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}

	// 2. Every snapshot is restorable: its manifest reads back and every chunk
	// it lists is indexed at a record that exists.
	live, nsnap, err := snapshot.LiveSet(s, *dir)
	if err != nil {
		fmt.Fprintf(stdout, "BAD snapshot: %v\n", err)
		return 1
	}
	var missing int
	for fp := range live {
		if loc, ok := s.Lookup(fp); !ok || !locs[loc] {
			missing++
		}
	}
	fmt.Fprintf(stdout, "verified %d records in %s: %d bad; %d snapshots need %d chunks, %d missing\n",
		records, time.Since(start).Round(time.Millisecond), bad, nsnap, len(live), missing)
	if garbage > 0 {
		fmt.Fprintf(stdout, "garbage: %d records, %s (%.1f%% of the store): harmless; doppel gc reclaims it where a segment has enough of it\n",
			garbage, units.Bytes(garbageBytes), 100*float64(garbageBytes)/float64(max(allBytes, 1)))
	}
	logger.Info("verify finished", "records", records, "bad", bad, "snapshots", nsnap, "missing", missing, "garbage", garbage)
	if bad > 0 || missing > 0 {
		return 1
	}
	return 0
}
