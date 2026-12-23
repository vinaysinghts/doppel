package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vinaysinghts/doppel/internal/runlog"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
)

// runIO is a command's stderr plus what its log lines need: the run's ID and
// the log file. It also remembers what the user was told, because the reason
// for a failure is often only printed.
type runIO struct {
	io.Writer
	id   string
	sink *runlog.Sink

	mu   sync.Mutex
	said []string // the last lines that are not log records
}

func (r *runIO) Write(b []byte) (int, error) {
	r.mu.Lock()
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "{") && !strings.HasPrefix(l, "time=") {
			r.said = append(r.said, l)
		}
	}
	if n := len(r.said); n > 5 {
		r.said = r.said[n-5:]
	}
	r.mu.Unlock()
	return r.Writer.Write(b)
}

// run executes one command and keeps a record of it: when it started, with
// what arguments, how it ended and why.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "logs" || args[0] == "snapshots" {
		return dispatch(ctx, args, stdout, stderr) // only looking
	}
	sink, err := runlog.Open(runlog.Dir())
	if err != nil {
		fmt.Fprintf(stderr, "doppel: no log of this run is kept: %v\n", err)
	}
	defer sink.Close()
	id := make([]byte, 4)
	rand.Read(id)
	rio := &runIO{Writer: stderr, id: hex.EncodeToString(id), sink: sink}
	log := slog.New(slog.NewJSONHandler(sink, nil)).With("run_id", rio.id, "cmd", args[0])
	log.Info("command started", "args", args, "pid", os.Getpid())
	start := time.Now()
	defer func() {
		if p := recover(); p != nil { // keep the reason, then fail as before
			log.Error("command crashed", "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			panic(p)
		}
	}()
	code := dispatch(ctx, args, stdout, rio)
	attrs := []any{"exit", code, "took", time.Since(start).Round(time.Millisecond).String()}
	if code == 0 {
		log.Info("command finished", attrs...)
		return code
	}
	rio.mu.Lock()
	why := strings.TrimPrefix(strings.Join(rio.said, " | "), "doppel: ")
	rio.mu.Unlock()
	level := slog.LevelError
	if code == 130 {
		level = slog.LevelWarn // Ctrl-C
	}
	log.Log(ctx, level, "command failed", append(attrs, "error", why)...)
	return code
}

// logs shows what earlier runs logged.
func logs(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("logs", flag.ContinueOnError)
	fl.SetOutput(stderr)
	since := fl.Duration("since", 24*time.Hour, "how far back to look")
	runID := fl.String("run", "", "all lines of one run (its ID, or \"last-failed\")")
	bad := fl.Bool("errors", false, "only warnings and errors")
	bundle := fl.String("bundle", "", "write the logs and facts about stores and this machine to a zip file")
	var stores []string
	fl.Func("store", "with -bundle: include facts about this store (repeatable)", func(s string) error { stores = append(stores, s); return nil })
	if err := fl.Parse(args); err != nil || fl.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: doppel logs [-since 24h] [-run ID|last-failed] [-errors] [-bundle FILE.zip [-store DIR]]")
		return 2
	}
	dir := runlog.Dir()
	if dir == "" {
		fmt.Fprintf(stderr, "doppel: logs are off (%s=off)\n", runlog.EnvDir)
		return 1
	}
	from := time.Now().Add(-*since)
	if *bundle != "" {
		var b bytes.Buffer
		if err := runlog.Bundle(&b, dir, from, map[string][]byte{"about.txt": about(stores)}); err != nil {
			fmt.Fprintf(stderr, "doppel: %v\n", err)
			return 1
		}
		if err := os.WriteFile(*bundle, b.Bytes(), 0o600); err != nil {
			fmt.Fprintf(stderr, "doppel: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote %s. It holds folder and file names, but no file contents: look through it before you share it.\n", *bundle)
		return 0
	}

	var lines []runlog.Line
	if err := runlog.Read(dir, from, func(l runlog.Line) { lines = append(lines, l) }); err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	if *runID == "last-failed" {
		*runID = "none"
		for _, l := range lines {
			if l.Msg == "command failed" || l.Msg == "command crashed" {
				*runID = l.Run
			}
		}
	}
	if *runID == "" && !*bad {
		listRuns(stdout, lines)
	} else {
		n := 0
		for _, l := range lines {
			if (*runID == "" || l.Run == *runID) && (!*bad || l.Level == "WARN" || l.Level == "ERROR") {
				printLine(stdout, l)
				n++
			}
		}
		if n == 0 {
			fmt.Fprintf(stdout, "nothing in the last %s\n", *since)
		}
	}
	fmt.Fprintf(stdout, "\nlog files: %s\n", dir)
	return 0
}

// listRuns prints one row per run.
func listRuns(w io.Writer, lines []runlog.Line) {
	type row struct {
		first           runlog.Line
		state, took, on string
		warn            int
	}
	runs := map[string]*row{}
	var order []string
	for _, l := range lines {
		r := runs[l.Run]
		if r == nil {
			r = &row{first: l, state: "running or killed"}
			runs[l.Run] = r
			order = append(order, l.Run)
		}
		switch l.Msg {
		case "command started":
			var args []string
			json.Unmarshal(l.Raw["args"], &args)
			r.on = strings.Join(args, " ")
		case "command finished":
			r.state, r.took = "ok", l.Str("took")
		case "command failed":
			r.state, r.took = "FAILED: "+l.Str("error"), l.Str("took")
		case "command crashed":
			r.state = "CRASHED: " + l.Str("panic")
		default:
			if l.Level == "WARN" || l.Level == "ERROR" {
				r.warn++
			}
		}
	}
	if len(order) == 0 {
		fmt.Fprintln(w, "no runs in this time")
		return
	}
	for _, id := range order {
		r := runs[id]
		fmt.Fprintf(w, "%s  %s  %-9s %s", r.first.Time.Local().Format("2006-01-02 15:04:05"), id, r.took, r.state)
		if r.warn > 0 {
			fmt.Fprintf(w, "  (%d warnings)", r.warn)
		}
		fmt.Fprintf(w, "\n    doppel %s\n", r.on)
	}
	fmt.Fprintln(w, "\ndoppel logs -run ID shows one run; -run last-failed the last one that failed")
}

func printLine(w io.Writer, l runlog.Line) {
	fmt.Fprintf(w, "%s  %-5s %s  %s", l.Time.Local().Format("2006-01-02 15:04:05"), l.Level, l.Run, l.Msg)
	keys := make([]string, 0, len(l.Raw))
	for k := range l.Raw {
		switch k {
		case "time", "level", "msg", "run_id":
		default:
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := string(l.Raw[k])
		if s := l.Str(k); s != "" {
			v = s
		}
		fmt.Fprintf(w, "  %s=%s", k, v)
	}
	fmt.Fprintln(w)
}

// about collects facts that help with a problem and aren't in the logs.
func about(stores []string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "time: %s\nsystem: %s/%s, %d CPUs, %s\n", time.Now().Format(time.RFC3339), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.Version())
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if strings.HasPrefix(s.Key, "vcs") {
				fmt.Fprintf(&b, "%s: %s\n", s.Key, s.Value)
			}
		}
	}
	for _, d := range stores {
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		u, err := store.ReadUsage(d)
		fmt.Fprintf(&b, "\nstore: %s\n", d)
		if err != nil {
			fmt.Fprintf(&b, "  %v\n", err)
			continue
		}
		fmt.Fprintf(&b, "  %d segments, %d bytes, %d chunks at the last checkpoint, %d bytes free on the disk\n", u.Segments, u.LogBytes, u.Chunks, diskFree(d))
		all, err := snapshot.List(d)
		if err != nil {
			fmt.Fprintf(&b, "  snapshots: %v\n", err)
		}
		for _, s := range all {
			fmt.Fprintf(&b, "  snapshot %s: %d files, %d bytes, %s\n", s.ID, s.Files, s.Bytes, s.Root)
		}
	}
	return b.Bytes()
}
