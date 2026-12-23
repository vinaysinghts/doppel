// Command dupfind reports files with identical content under a directory.
//
//	dupfind [-min-size N] [-workers N] [-hash sha256|blake3] [-json] [-v] <dir>
//	dupfind -zips [-workers N] [-hash sha256|blake3] [-json] [-v] <dir>
//
// -zips reports which zip files hold nothing that isn't also outside them.
//
// Ctrl-C stops hashing promptly and exits with status 130.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/vinaysinghts/doppel/internal/dupes"
	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
	"github.com/vinaysinghts/doppel/internal/units"
)

func main() {
	// Ctrl-C cancels ctx instead of killing the process, so workers stop
	// cleanly between reads and open files are closed.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop() // os.Exit skips deferred calls, so release the signal handler first
	os.Exit(code)
}

// run is separated from main so it can be tested without exiting the process.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("dupfind", flag.ContinueOnError)
	fl.SetOutput(stderr)
	minSize := fl.Int64("min-size", 1, "skip files smaller than this many bytes")
	asJSON := fl.Bool("json", false, "print results as JSON")
	verbose := fl.Bool("v", false, "print per-file errors and ignored hardlinks")
	workers := fl.Int("workers", 0, "files hashed in parallel (0 = one per CPU)")
	algoFlag := fl.String("hash", string(hashing.SHA256), "hash algorithm: sha256 or blake3")
	zipMode := fl.Bool("zips", false, "instead, check which zip files are fully covered by files outside them (ignores -min-size)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: dupfind [-zips] [-min-size N] [-workers N] [-hash sha256|blake3] [-json] [-v] <dir>")
		return 2
	}
	// Validate once, up front, so a typo fails before any work starts
	// rather than inside every worker.
	algo := hashing.Algorithm(*algoFlag)
	if _, err := hashing.New(algo); err != nil {
		fmt.Fprintf(stderr, "dupfind: %v\n", err)
		return 2
	}
	root := fl.Arg(0)
	if *zipMode {
		return checkZips(ctx, root, algo, *workers, *asJSON, *verbose, stdout, stderr)
	}

	start := time.Now()
	sc, err := scan.Walk(root, scan.Options{MinSize: *minSize})
	if err != nil {
		fmt.Fprintf(stderr, "dupfind: %v\n", err)
		return 1
	}
	scanDur := time.Since(start)

	res, err := dupes.Find(ctx, sc.Files, dupes.Options{
		Workers: *workers,
		NewHash: func() dupes.HashFunc {
			h, _ := hashing.New(algo) // validated above
			return h.File
		},
	})
	total := time.Since(start)
	if errors.Is(err, context.Canceled) {
		fmt.Fprintf(stderr, "dupfind: interrupted after hashing %d of %d candidates (%s)\n",
			res.Stats.Hashed, res.Stats.Candidates, units.Bytes(res.Stats.BytesHashed))
		return 130
	}

	errs := append(sc.Errors, res.Errors...)
	if *verbose {
		for _, e := range errs {
			fmt.Fprintf(stderr, "skipped: %v\n", e)
		}
		for _, h := range sc.Hardlinks {
			fmt.Fprintf(stderr, "hardlink ignored: %s\n", h)
		}
		for _, c := range res.Changed {
			fmt.Fprintf(stderr, "changed during scan, skipped: %s\n", c)
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(struct {
			Algorithm hashing.Algorithm `json:"algorithm"`
			Groups    []dupes.Group     `json:"groups"`
			Stats     dupes.Stats       `json:"stats"`
			Skipped   int               `json:"skipped"`
			Hardlinks int               `json:"hardlinks_ignored"`
			Millis    int64             `json:"millis"`
		}{algo, res.Groups, res.Stats, len(errs), len(sc.Hardlinks), total.Milliseconds()})
		return 0
	}

	for _, g := range res.Groups {
		fmt.Fprintf(stdout, "%d copies, %s each, %s wasted  [%s]\n",
			len(g.Paths), units.Bytes(g.Size), units.Bytes(g.Wasted()), g.Hash[:12])
		for _, p := range g.Paths {
			fmt.Fprintf(stdout, "  %s\n", p)
		}
	}
	s := res.Stats
	fmt.Fprintf(stdout, "\n%d files scanned, %d size-matched candidates, %d hashed (%s read)\n",
		s.FilesScanned, s.Candidates, s.Hashed, units.Bytes(s.BytesHashed))
	fmt.Fprintf(stdout, "%d duplicate groups, %s recoverable\n", s.Groups, units.Bytes(s.WastedBytes))
	fmt.Fprintf(stdout, "walk %v, total %v, %d workers, hash %s, %d skipped, %d hardlinks ignored, %d changed during scan\n",
		scanDur.Round(time.Millisecond), total.Round(time.Millisecond), s.Workers, algo, len(errs), len(sc.Hardlinks), s.Changed)
	return 0
}
