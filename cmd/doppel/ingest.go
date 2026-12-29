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
	"path/filepath"
	"sort"
	"sync/atomic"
	"time"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/faults"
	"github.com/vinaysinghts/doppel/internal/manifest"
	"github.com/vinaysinghts/doppel/internal/pool"
	"github.com/vinaysinghts/doppel/internal/scan"
	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
	"github.com/vinaysinghts/doppel/internal/units"
)

// job is one file that must be read; idx is its slot in the sorted entry list.
type job struct {
	idx  int
	rel  string
	file scan.File
}

type fileResult struct {
	idx                     int
	path                    string
	bytes                   int64
	chunks, newChunks, dups int
	orphans, shared         int
	newBytes                int64
	fps                     []segment.Fingerprint
	t                       stages
	err                     error
}

// relPath is a file's path inside the backup: relative to root, '/'-separated.
func relPath(root string, rootIsFile bool, path string) (string, error) {
	if rootIsFile {
		return filepath.Base(path), nil
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// unchanged reports whether f still matches what the last snapshot recorded,
// and whether every chunk it listed is still in the store. If so, the file
// is not opened at all: on the user's Mac an open costs ~6 ms (ADR 0011).
func unchanged(st *store.Store, f scan.File, prev manifest.Entry) bool {
	size, mt, ct, ino := f.State.Fields()
	if size != prev.Size || mt != prev.MTimeNs || ct != prev.CTimeNs || ino != prev.Inode ||
		f.Mode != prev.Mode {
		return false
	}
	for _, fp := range prev.Chunks {
		if _, ok := st.Use(fp); !ok {
			return false
		}
	}
	return true
}

func ingest(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("ingest", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder (created if missing)")
	workers := fl.Int("workers", 0, "files processed at once (0 = one per CPU)")
	minK := fl.Int("min", 4, "FastCDC minimum chunk, KiB")
	avgK := fl.Int("avg", 16, "FastCDC target average chunk, KiB")
	maxK := fl.Int("max", 128, "FastCDC maximum chunk, KiB")
	full := fl.Bool("full", false, "read every file, even ones unchanged since the last snapshot")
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
	root, err := filepath.Abs(fl.Arg(0))
	if err != nil {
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
	runStart := time.Now()
	var ph phases
	nw := pool.Size(*workers)
	chunking := fmt.Sprintf("fastcdc %d/%d/%d KiB", *minK, *avgK, *maxK)
	logger.Info("ingest started", "store", *dir, "root", root, "workers", nw, "chunking", chunking, "full", *full)

	t := time.Now()
	s, err := openStore(ctx, *dir, shared.Together, logger, stdout)
	ph.open = time.Since(t)
	if err != nil {
		logger.Error("open failed", "err", err)
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer s.Close() // for early returns; the normal path closes it below
	syncsBefore := s.Stats().Log.Syncs

	// The previous snapshot of this root says which files can be skipped.
	prev := map[string]manifest.Entry{}
	prevSnap, havePrev, err := snapshot.Latest(*dir, "", root)
	if err != nil {
		logger.Warn("could not list snapshots; reading every file", "err", err)
		havePrev = false
	}
	t = time.Now()
	if havePrev && !*full {
		t0 := time.Now()
		mr, err := snapshot.OpenManifest(s.Store, prevSnap)
		for err == nil {
			var e manifest.Entry
			if e, err = mr.Next(); err == nil {
				prev[e.Path] = e
			}
		}
		if !errors.Is(err, io.EOF) {
			logger.Warn("previous manifest unreadable; reading every file", "snapshot", prevSnap.ID, "err", err)
			prev = map[string]manifest.Entry{}
		} else {
			logger.Info("previous snapshot loaded", "snapshot", prevSnap.ID, "files", len(prev),
				"took", time.Since(t0).Round(time.Millisecond))
		}
	}

	ph.prev = time.Since(t)
	walkStart := time.Now()
	walk, err := scan.Walk(root, scan.Options{MinSize: 0}) // empty files are part of a backup too
	if err != nil {
		logger.Error("walk failed", "err", err)
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	rootIsFile := len(walk.Files) == 1 && walk.Files[0].Path == root
	entries := make([]*manifest.Entry, len(walk.Files)) // sorted by rel path; nil = not in this snapshot
	rels := make([]string, len(walk.Files))
	for i, f := range walk.Files {
		if rels[i], err = relPath(root, rootIsFile, f.Path); err != nil {
			logger.Warn("skipping file", "path", f.Path, "err", err)
		}
	}
	order := make([]int, len(walk.Files))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return rels[order[a]] < rels[order[b]] })

	var jobs []job
	var totalBytes, skippedBytes int64
	var skipped int
	for slot, i := range order {
		f, rel := walk.Files[i], rels[i]
		if rel == "" {
			continue
		}
		totalBytes += f.Size
		if p, ok := prev[rel]; ok && unchanged(s.Store, f, p) {
			entries[slot] = &p
			skipped++
			skippedBytes += f.Size
			continue
		}
		jobs = append(jobs, job{idx: slot, rel: rel, file: f})
	}
	prev = nil // free it: unchanged entries were copied out
	ph.walk = time.Since(walkStart)
	logger.Info("walk done", "files", len(walk.Files), "bytes", totalBytes, "unchanged_skipped", skipped,
		"to_read", len(jobs), "hardlinks_not_stored", len(walk.Hardlinks), "walk_errors", len(walk.Errors),
		"took", time.Since(walkStart).Round(time.Millisecond))
	for _, e := range walk.Errors {
		logger.Warn("walk error", "err", e)
	}

	// Progress counters: written by the collector, read by the ticker.
	var doneFiles, doneBytes, doneNew, doneOrphans atomic.Int64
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
				attrs := []any{"files", fmt.Sprintf("%d/%d", files, len(jobs)),
					"read", units.Bytes(b), "mb_per_s", fmt.Sprintf("%.0f", float64(b)/secs/1e6),
					"new_bytes", units.Bytes(doneNew.Load()), "orphans", doneOrphans.Load(),
					slog.Group("raw", "files_done", files, "files_total", len(jobs), "bytes_done", b,
						"bytes_total", totalBytes-skippedBytes, "bytes_new", doneNew.Load())}
				logger.Info("progress", append(attrs, runtimeAttrs()...)...)
			case <-stopProgress:
				return
			}
		}
	}()

	newWorker := func() func(context.Context, job) fileResult {
		sp, _ := chunk.NewFastCDC(params) // validated above
		return func(ctx context.Context, j job) fileResult {
			done, err := shared.Slot(ctx) // a server's jobs share the CPUs
			if err != nil {
				return fileResult{idx: j.idx, path: j.file.Path, err: err}
			}
			defer done()
			r := ingestFile(ctx, s.Store, sp, j.file)
			r.idx = j.idx
			return r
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
			// Its chunks are stored and valid, but they don't form one consistent
			// version of the file, so it stays out of this snapshot.
			changed++
			logger.Warn("file changed while reading; not in this snapshot", "path", r.path)
			return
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
		j := jobsByIdx(jobs, r.idx)
		size, mt, ct, ino := j.file.State.Fields()
		entries[r.idx] = &manifest.Entry{Path: j.rel, Mode: j.file.Mode, Size: size, MTimeNs: mt,
			CTimeNs: ct, Inode: ino, Chunks: r.fps}
		files++
		total.bytes += r.bytes
		total.chunks += r.chunks
		total.newChunks += r.newChunks
		total.dups += r.dups
		total.newBytes += r.newBytes
		total.orphans += r.orphans
		total.shared += r.shared
		doneOrphans.Add(int64(r.orphans))
		doneFiles.Add(1)
		doneBytes.Add(r.bytes)
		doneNew.Add(r.newBytes)
	}
	runErr := pool.Run(ctx, jobs, nw, newWorker, collect)
	elapsed := time.Since(start)
	ph.read = elapsed
	close(stopProgress)
	<-progressDone

	logger.Info("files read", "files", files, "took", elapsed.Round(time.Millisecond))

	// Commit point: data is durable, now the manifest, then the snapshot file.
	var snap snapshot.Snapshot
	var snapErr error
	t = time.Now()
	if ctx.Err() == nil && runErr == nil {
		t0 := time.Now()
		id := make([]byte, 2)
		rand.Read(id)
		now := time.Now()
		snap = snapshot.Snapshot{ID: snapshot.NewID(now, hex.EncodeToString(id)), Time: now,
			Root: root, Chunking: chunking}
		snapErr = snapshot.WriteManifest(s.Store, params, &snap, func(add func(manifest.Entry) error) error {
			for _, e := range entries {
				if e == nil {
					continue
				}
				snap.Files++
				snap.Bytes += e.Size
				if err := add(*e); err != nil {
					return err
				}
			}
			return nil
		})
		if snapErr == nil {
			snapErr = snapshot.Save(*dir, snap)
		}
		if snapErr != nil {
			logger.Error("snapshot not saved", "err", snapErr)
		} else {
			logger.Info("snapshot saved", "snapshot", snap.ID, "files", snap.Files, "bytes", snap.Bytes,
				"manifest_bytes", snap.ManifestBytes, "manifest_chunks", len(snap.Manifest),
				"took", time.Since(t0).Round(time.Millisecond))
		}
	}

	ph.snapshot = time.Since(t)
	st := s.Stats()
	syncs := st.Log.Syncs - syncsBefore // of the store: jobs running beside this one add to it
	t = time.Now()
	closeErr := s.Close() // writes the checkpoint
	ph.close = time.Since(t)
	wall := time.Since(runStart)

	fmt.Fprintf(stdout, "\n%d files, %s under %s\n", len(walk.Files), units.Bytes(totalBytes), root)
	fmt.Fprintf(stdout, "unchanged since last snapshot, not opened: %d files, %s\n", skipped, units.Bytes(skippedBytes))
	fmt.Fprintf(stdout, "read: %d files, %s in %s (%.0f MB/s)\n", files, units.Bytes(total.bytes),
		elapsed.Round(time.Millisecond), float64(total.bytes)/elapsed.Seconds()/1e6)
	fmt.Fprintf(stdout, "chunks:  %d read, %d new, %d already stored (%s)\n",
		total.chunks, total.newChunks, total.dups, chunking)
	if total.bytes > 0 {
		fmt.Fprintf(stdout, "written: %s new data, %.1f%% of what was read was already stored\n",
			units.Bytes(total.newBytes), 100*(1-float64(total.newBytes)/float64(total.bytes)))
	}
	fmt.Fprintf(stdout, "fsyncs:  %d, orphans: %d, duplicate writes avoided in flight: %d, store now holds %d chunks\n", syncs, total.orphans, total.shared, st.Entries)
	if changed > 0 {
		fmt.Fprintf(stdout, "changed during ingest (left out of the snapshot): %d files\n", changed)
	}
	if n := len(walk.Hardlinks); n > 0 {
		fmt.Fprintf(stdout, "hardlinks: %d extra paths to already-stored files not recorded (restore gives one path)\n", n)
	}
	if snap.ID != "" && snapErr == nil {
		fmt.Fprintf(stdout, "snapshot: %s (%d files, manifest %s in %d chunks)\n",
			snap.ID, snap.Files, units.Bytes(snap.ManifestBytes), len(snap.Manifest))
	}
	ph.print(stdout, wall)
	printStages(stdout, total.t, elapsed, nw, files)

	logger.Info("ingest finished", append([]any{"files", len(walk.Files), "read", files, "skipped", skipped,
		"bytes_read", total.bytes, "new_bytes", total.newBytes, "new_chunks", total.newChunks,
		"orphans", total.orphans, "shared_in_flight", total.shared, "fsyncs", syncs, "snapshot", snap.ID, "errors", len(errs),
		"took", wall.Round(time.Millisecond), "open_store", ph.open.Round(time.Millisecond),
		"load_previous", ph.prev.Round(time.Millisecond), "walk", ph.walk.Round(time.Millisecond),
		"read_files", ph.read.Round(time.Millisecond), "write_snapshot", ph.snapshot.Round(time.Millisecond),
		"checkpoint", ph.close.Round(time.Millisecond), stageAttr(total.t, elapsed, nw)}, runtimeAttrs()...)...)
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(stderr, "doppel: interrupted; no snapshot saved. Stored chunks are durable: re-run to finish.")
		return 130
	case runErr != nil || closeErr != nil || snapErr != nil:
		fmt.Fprintf(stderr, "doppel: %v\n", errors.Join(runErr, closeErr, snapErr))
		return 1
	case len(errs) > 0:
		return 1
	}
	return 0
}

// phases is the whole run's wall time, step by step. The stage table only
// covers reading files; on an incremental run the other steps are the run.
type phases struct {
	open, prev, walk, read, snapshot, close time.Duration
}

func (p phases) print(w io.Writer, total time.Duration) {
	fmt.Fprintf(w, "\ntotal %s: open store %s, load previous snapshot %s, walk %s, read files %s, write snapshot %s, checkpoint %s\n",
		total.Round(time.Millisecond), p.open.Round(time.Millisecond), p.prev.Round(time.Millisecond),
		p.walk.Round(time.Millisecond), p.read.Round(time.Millisecond), p.snapshot.Round(time.Millisecond),
		p.close.Round(time.Millisecond))
}

// stageAttr is the stage table as a log group, for tools that draw it.
func stageAttr(t stages, wall time.Duration, workers int) slog.Attr {
	return slog.Group("stages", "open", t.Open, "read_chunk", t.Read, "hash", t.Hash, "index", t.Index,
		"append", t.Append, "fsync", t.Fsync, "check", t.Check, "idle", max(0, time.Duration(workers)*wall-t.total()))
}

// jobsByIdx finds the job for a slot. jobs are in slot order, so binary search.
func jobsByIdx(jobs []job, idx int) job {
	i := sort.Search(len(jobs), func(i int) bool { return jobs[i].idx >= idx })
	return jobs[i]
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
	r.bytes, r.err = sp.Split(faults.Reader(in, faults.SourceRead, f.Path), func(c chunk.Chunk) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fp, _, err := b.Add(c.Data)
		r.fps = append(r.fps, fp)
		return err
	})
	split := time.Since(t1)
	if err := b.Commit(); r.err == nil {
		r.err = err
	}
	r.chunks, r.newChunks, r.dups, r.newBytes, r.orphans, r.shared = b.Chunks, b.New, b.Dups, b.NewBytes, b.Orphans, b.Shared
	r.t.Hash, r.t.Index, r.t.Append, r.t.Fsync = b.HashTime, b.IndexTime, b.AppendTime, b.SyncTime
	r.t.Read = split - b.HashTime - b.IndexTime - b.AppendTime // what Split spent outside our callback
	if r.err == nil {
		t2 := time.Now()
		r.err = in.Check(r.bytes)
		r.t.Check = time.Since(t2)
	}
	return r
}
