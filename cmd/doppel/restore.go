package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vinaysinghts/doppel/internal/manifest"
	"github.com/vinaysinghts/doppel/internal/pool"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
	"github.com/vinaysinghts/doppel/internal/units"
)

func snapshots(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("snapshots", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder")
	if err := fl.Parse(args); err != nil || *dir == "" {
		fmt.Fprintln(stderr, "usage: doppel snapshots -store DIR")
		return 2
	}
	all, err := snapshot.List(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	if len(all) == 0 {
		fmt.Fprintln(stdout, "no snapshots")
		return 0
	}
	fmt.Fprintf(stdout, "%-22s %-20s %10s %10s %10s  %s\n", "ID", "TIME", "FILES", "SIZE", "MANIFEST", "ROOT")
	for _, s := range all {
		fmt.Fprintf(stdout, "%-22s %-20s %10d %10s %10s  %s\n", s.ID, s.Time.Local().Format("2006-01-02 15:04:05"),
			s.Files, units.Bytes(s.Bytes), units.Bytes(s.ManifestBytes), onClient(s.Root, s.Client))
	}
	return 0
}

// onClient names a folder, and its machine unless it is this one.
func onClient(root, client string) string {
	if client == "" {
		return root
	}
	return root + " on " + client
}

// pickSnapshot resolves -snapshot: an ID, or "latest" (of -root if given).
func pickSnapshot(dir, id, root string) (snapshot.Snapshot, error) {
	if id != "latest" {
		return snapshot.Load(dir, id)
	}
	all, err := snapshot.List(dir)
	if err != nil {
		return snapshot.Snapshot{}, err
	}
	for i := len(all) - 1; i >= 0; i-- {
		if root == "" || all[i].Root == root {
			return all[i], nil
		}
	}
	return snapshot.Snapshot{}, errors.New("no matching snapshot")
}

type restoreResult struct {
	path  string
	bytes int64
	err   error
}

func restore(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("restore", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "store folder")
	id := fl.String("snapshot", "latest", "snapshot ID, or latest")
	root := fl.String("root", "", "with -snapshot latest: the newest snapshot of this backed-up path")
	to := fl.String("to", "", "folder to restore into (created; files must not already exist)")
	only := fl.String("only", "", "restore only paths starting with this prefix")
	overwrite := fl.Bool("overwrite", false, "replace files that already exist in -to")
	workers := fl.Int("workers", 0, "files restored at once (0 = one per CPU)")
	every := fl.Duration("progress", 5*time.Second, "log progress this often (0 = off)")
	lf := addLogFlags(fl)
	pf := addProfFlags(fl)
	if err := fl.Parse(args); err != nil || *dir == "" || *to == "" {
		fmt.Fprintln(stderr, "usage: doppel restore -store DIR [-snapshot ID|latest] [-only PREFIX] -to DEST")
		return 2
	}
	logger, closeLog, err := lf.newLogger(stderr, "restore")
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
	if *root != "" {
		if *root, err = filepath.Abs(*root); err != nil {
			fmt.Fprintf(stderr, "doppel: %v\n", err)
			return 2
		}
	}
	s, err := openExisting(ctx, *dir, shared.Together, logger, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer s.Close()
	// Only now: if the snapshot is forgotten from here on, GC still keeps its
	// chunks until this restore is done.
	snap, err := pickSnapshot(*dir, *id, *root)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: snapshot: %v\n", err)
		return 1
	}

	mr, err := snapshot.OpenManifest(s.Store, snap)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	var todo []manifest.Entry
	absent := 0               // chunks that are damaged or deleted
	tops := map[string]bool{} // top-level names, to suggest when -only matches nothing
	for {
		e, err := mr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fmt.Fprintf(stderr, "doppel: manifest of %s: %v\n", snap.ID, err)
			return 1
		}
		// A manifest is data: never let a path in it escape the target folder.
		if !filepath.IsLocal(filepath.FromSlash(e.Path)) {
			logger.Error("unsafe path in manifest, skipped", "path", e.Path)
			continue
		}
		if strings.HasPrefix(e.Path, *only) {
			for _, fp := range e.Chunks { // see snapshot.OpenManifest
				if _, ok := s.Use(fp); !ok {
					absent++
				}
			}
			todo = append(todo, e)
		}
		if len(tops) < 1000 {
			top, _, _ := strings.Cut(e.Path, "/")
			tops[top] = true
		}
	}
	if absent > 0 {
		if _, err := snapshot.Load(*dir, snap.ID); errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(stderr, "doppel: snapshot %s was deleted just as this restore started; nothing was written\n", snap.ID)
			return 1
		}
		logger.Error("chunks missing from the store; files that need them will fail", "missing", absent)
	}
	if len(todo) == 0 && *only != "" {
		names := make([]string, 0, len(tops))
		for n := range tops {
			names = append(names, n)
		}
		sort.Strings(names)
		if len(names) > 20 {
			names = append(names[:20], "…")
		}
		fmt.Fprintf(stderr, "doppel: no file in snapshot %s starts with %q.\n-only is a path inside %s; top-level names there: %s\n",
			snap.ID, *only, snap.Root, strings.Join(names, ", "))
		return 1
	}
	logger.Info("restore started", "snapshot", snap.ID, "root", snap.Root, "files", len(todo), "to", *to)

	start := time.Now()
	var todoBytes int64
	for _, e := range todo {
		todoBytes += e.Size
	}
	lastLog := start
	newWorker := func() func(context.Context, manifest.Entry) restoreResult {
		return func(ctx context.Context, e manifest.Entry) restoreResult {
			done, err := shared.Slot(ctx)
			if err != nil {
				return restoreResult{path: e.Path, err: err}
			}
			defer done()
			n, err := restoreFile(ctx, s.Store, *to, e, *overwrite)
			return restoreResult{path: e.Path, bytes: n, err: err}
		}
	}
	var files int
	var bytes int64
	var errs []error
	collect := func(r restoreResult) {
		if r.err != nil {
			if !errors.Is(r.err, context.Canceled) {
				errs = append(errs, fmt.Errorf("%s: %w", r.path, r.err))
				logger.Error("restore failed", "path", r.path, "err", r.err)
			}
			return
		}
		logger.Debug("restored", "path", r.path, "bytes", r.bytes)
		files++
		bytes += r.bytes
		if *every > 0 && time.Since(lastLog) >= *every { // the collector is one goroutine
			lastLog = time.Now()
			logger.Info("progress", "files", fmt.Sprintf("%d/%d", files, len(todo)), "written", units.Bytes(bytes),
				slog.Group("raw", "files_done", files, "files_total", len(todo), "bytes_done", bytes, "bytes_total", todoBytes))
		}
	}
	runErr := pool.Run(ctx, todo, *workers, newWorker, collect)
	elapsed := time.Since(start)

	fmt.Fprintf(stdout, "restored %d of %d files, %s from snapshot %s to %s in %s (%.0f MB/s)\n",
		files, len(todo), units.Bytes(bytes), snap.ID, *to, elapsed.Round(time.Millisecond),
		float64(bytes)/elapsed.Seconds()/1e6)
	logger.Info("restore finished", "files", files, "bytes", bytes, "errors", len(errs), "took", elapsed.Round(time.Millisecond))
	for _, e := range errs {
		fmt.Fprintf(stderr, "error: %v\n", e)
	}
	switch {
	case ctx.Err() != nil:
		return 130
	case runErr != nil || len(errs) > 0:
		return 1
	}
	return 0
}

// restoreFile writes one file: chunks in order, each verified against its
// fingerprint by store.Get, into a temporary name that is renamed into place
// only when complete. A half-restored file never appears under its real name.
func restoreFile(ctx context.Context, s *store.Store, dest string, e manifest.Entry, overwrite bool) (int64, error) {
	target := filepath.Join(dest, filepath.FromSlash(e.Path))
	if !overwrite {
		if _, err := os.Lstat(target); err == nil {
			return 0, fmt.Errorf("%s already exists (use -overwrite)", target)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, err
	}
	tmp := target + ".doppel-tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, fp := range e.Chunks {
		if err := ctx.Err(); err != nil {
			f.Close()
			os.Remove(tmp)
			return n, err
		}
		data, err := s.Get(fp)
		if err == nil {
			_, err = f.Write(data)
		}
		if err != nil {
			f.Close()
			os.Remove(tmp)
			return n, err
		}
		n += int64(len(data))
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return n, err
	}
	if n != e.Size {
		os.Remove(tmp)
		return n, fmt.Errorf("restored %d bytes, manifest says %d", n, e.Size)
	}
	if err := os.Chmod(tmp, e.Mode&fs.ModePerm); err != nil {
		os.Remove(tmp)
		return n, err
	}
	mt := time.Unix(0, e.MTimeNs)
	if err := os.Chtimes(tmp, mt, mt); err != nil {
		os.Remove(tmp)
		return n, err
	}
	return n, os.Rename(tmp, target)
}
