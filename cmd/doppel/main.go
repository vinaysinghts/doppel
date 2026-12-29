// Command doppel stores files as deduplicated chunks and inspects the store.
//
//	doppel ingest    -store DIR [-workers N] [-full] PATH
//	doppel restore   -store DIR [-snapshot ID] [-only PREFIX] -to DEST
//	doppel snapshots -store DIR
//	doppel forget    -store DIR (-snapshot ID | -keep-last N)
//	doppel gc        -store DIR [-min-garbage 0.2] [-dry-run]
//	doppel serve     [-addr 127.0.0.1:7420] [-practice]   web UI for all stores, API and /metrics
//	doppel push      [-server URL] -store ID|DIR PATH   back up through a server's API
//	doppel agent     [-join URL] [-allow DIR]... let a server browse and back up this machine
//	doppel testdata  -to DIR [-size 500MiB] [-copies 20] [-edited 20] | -to DIR -change 5 | -to DIR -add 50MiB
//	doppel damage    -store DIR   break one byte of a store that holds only test data
//	doppel logs      [-since 24h] [-run ID|last-failed] [-errors] [-bundle FILE.zip]
//	doppel stats     -store DIR
//	doppel verify    -store DIR
//
// Logging (all commands): -log-level debug|info|warn|error, -log-format
// text|json, -log-file PATH. Logs go to stderr by default; the final report
// goes to stdout. Every run is also logged to a file per day, kept for 30 days:
// see doppel logs. DOPPEL_LOG_DIR moves these files, or "off" stops them. At debug level every file and every batch is logged.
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
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/vinaysinghts/doppel/internal/faults"
	"github.com/vinaysinghts/doppel/internal/runlog"
	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/store"
	"github.com/vinaysinghts/doppel/internal/units"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // Ctrl-C; and what Kubernetes, systemd and `docker stop` send
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func dispatch(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: doppel ingest|restore|snapshots|forget|gc|stats|verify|push|logs|testdata|damage|serve -store DIR [flags]")
		return 2
	}
	switch args[0] {
	case "ingest":
		return ingest(ctx, args[1:], stdout, stderr)
	case "stats":
		return stats(ctx, args[1:], stdout, stderr)
	case "verify":
		return verify(ctx, args[1:], stdout, stderr)
	case "restore":
		return restore(ctx, args[1:], stdout, stderr)
	case "snapshots":
		return snapshots(args[1:], stdout, stderr)
	case "forget":
		return forget(args[1:], stdout, stderr)
	case "gc":
		return gc(ctx, args[1:], stdout, stderr)
	case "testdata":
		return testdata(args[1:], stdout, stderr)
	case "damage":
		return damage(ctx, args[1:], stdout, stderr)
	case "logs":
		return logs(args[1:], stdout, stderr)
	case "push":
		return push(ctx, args[1:], stdout, stderr)
	case "agent":
		return agent(ctx, args[1:], stdout, stderr)
	case "remote-backup": // a job of the server
		return remoteBackup(ctx, args[1:], stdout, stderr)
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
	id := "-"
	if r, ok := stderr.(*runIO); ok {
		id, h = r.id, runlog.NewHandler(h, r.sink, level)
	}
	return slog.New(h).With("run_id", id, "cmd", cmd), closeFn, nil
}

// opened is a store as commands see it: their own, or one shared with the
// other jobs of a server. Close does the right thing for both.
type opened struct {
	*store.Store
	close func() error
	once  sync.Once
}

func (o *opened) Close() error {
	var err error
	o.once.Do(func() { err = o.close() })
	return err
}

// openExisting is openStore for commands that must not create a store.
func openExisting(ctx context.Context, dir string, mode shared.Mode, logger *slog.Logger, stdout io.Writer) (*opened, error) {
	if !store.Exists(dir) {
		return nil, fmt.Errorf("no store in %s (wrong path, or a disk that isn't connected?)", dir)
	}
	return openStore(ctx, dir, mode, logger, stdout)
}

// openShared is how a server opens the stores its jobs share. Events of one
// job are logged by the job; only the store's own problems go to logger.
func openShared(logger *slog.Logger) func(string) (*store.Store, store.OpenReport, error) {
	return func(dir string) (*store.Store, store.OpenReport, error) {
		return store.Open(dir, store.Options{Logger: logger,
			ObserveFsync: func(d time.Duration) {
				if !faults.On(dir) { // a slow disk that we made up is not news
					fsyncWait.Observe(d.Seconds())
				}
			}})
	}
}

// openStore opens the store and prints how the index was rebuilt. Under a
// server it borrows the shared one, waiting if mode requires it.
func openStore(ctx context.Context, dir string, mode shared.Mode, logger *slog.Logger, stdout io.Writer) (*opened, error) {
	if set := shared.From(ctx); set != nil {
		h, err := set.Borrow(ctx, dir, mode, 0)
		if err != nil {
			return nil, err
		}
		if rep := h.Report; rep != nil {
			logger.Info("index ready", "checkpoint", rep.Checkpoint, "from_checkpoint", rep.FromCkpt,
				"replayed", rep.Replayed, "entries", rep.Entries, "took", rep.Took)
			printOpened(stdout, dir, *rep)
		} else {
			fmt.Fprintf(stdout, "%s is already open for another job: %d chunks\n", dir, h.Store.Stats().Entries)
		}
		return &opened{Store: h.Store, close: h.Release}, nil
	}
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
	printOpened(stdout, dir, rep)
	if rep.Entries > 0 && after.HeapAlloc > before.HeapAlloc {
		mem := int64(after.HeapAlloc - before.HeapAlloc)
		fmt.Fprintf(stdout, "index: %d entries, %s in memory (%.0f bytes/entry)\n", rep.Entries,
			units.Bytes(mem), float64(mem)/float64(rep.Entries))
	}
	return &opened{Store: s, close: s.Close}, nil
}

func printOpened(stdout io.Writer, dir string, rep store.OpenReport) {
	fmt.Fprintf(stdout, "opened %s in %s: checkpoint %s, %d entries from it, %d log records replayed\n",
		dir, rep.Took.Round(time.Millisecond), rep.Checkpoint, rep.FromCkpt, rep.Replayed)
	if n := rep.Log.TruncatedBytes; n > 0 {
		fmt.Fprintf(stdout, "log recovery: cut an unfinished write of %d bytes from the end\n", n)
	}
	for i, d := range rep.Damaged {
		if i == maxShown {
			fmt.Fprintf(stdout, "... and %d more damaged ranges\n", len(rep.Damaged)-maxShown)
			break
		}
		why := "an unfinished write"
		if d.WasDurable {
			why = "damaged after it was written; check the disk"
		}
		fmt.Fprintf(stdout, "WARNING: skipped %d bytes in segment %d at byte %d (%s). Records after it are kept\n", d.Length, d.Segment, d.Offset, why)
	}
	if rep.Unindexed > 0 {
		fmt.Fprintf(stdout, "%d chunks were in there. Back up again to store good copies, then run verify\n", rep.Unindexed)
	}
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

func stats(ctx context.Context, args []string, stdout, stderr io.Writer) int {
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
	s, err := openExisting(ctx, *dir, shared.Together, logger, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer s.Close()
	var records int
	var data int64
	segs := map[uint32]bool{}
	damaged, err := s.Scan(func(loc segment.Location, _ segment.Fingerprint) error {
		records++
		data += int64(loc.Length)
		segs[loc.Segment] = true
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	st := s.Stats()
	fmt.Fprintf(stdout, "log: %d records in %d segments, %s of chunk data\n", records, len(segs), units.Bytes(data))
	fmt.Fprintf(stdout, "index: %d live chunks, %d orphan records (duplicates kept only in the log)\n",
		st.Entries, records-st.Entries)
	if len(damaged) > 0 {
		fmt.Fprintf(stdout, "damage: %d ranges can't be read; run verify\n", len(damaged))
	}
	return 0
}
