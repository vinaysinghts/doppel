// Command chunkstat measures how much space deduplication would save in a
// folder: whole files vs chunks (fixed-size or FastCDC). It only reads.
//
//	chunkstat [-mode fastcdc|fixed] [-min 16] [-avg 64] [-max 256] [-hash sha256|blake3]
//	          [-workers N] [-min-size N] [-json] [-v] <dir>
//
// Sizes for -min, -avg and -max are in KiB. Fixed mode cuts every -avg KiB.
// Ctrl-C stops promptly and exits with status 130.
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

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/chunkstat"
	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
	"github.com/vinaysinghts/doppel/internal/units"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("chunkstat", flag.ContinueOnError)
	fl.SetOutput(stderr)
	mode := fl.String("mode", string(chunkstat.FastCDC), "chunking: fastcdc or fixed")
	minK := fl.Int("min", chunk.DefaultParams.Min>>10, "FastCDC minimum chunk size, KiB")
	avgK := fl.Int("avg", chunk.DefaultParams.Avg>>10, "average chunk size, KiB (fixed mode: the chunk size)")
	maxK := fl.Int("max", chunk.DefaultParams.Max>>10, "FastCDC maximum chunk size, KiB")
	algo := fl.String("hash", string(hashing.SHA256), "fingerprint: sha256 or blake3")
	workers := fl.Int("workers", 0, "files processed in parallel (0 = one per CPU)")
	minSize := fl.Int64("min-size", 1, "skip files smaller than this many bytes")
	asJSON := fl.Bool("json", false, "print the report as JSON")
	verbose := fl.Bool("v", false, "list skipped and changed files")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: chunkstat [-mode fastcdc|fixed] [-min KiB] [-avg KiB] [-max KiB] [-hash sha256|blake3] [-workers N] [-json] [-v] <dir>")
		return 2
	}

	opts := chunkstat.Options{
		Mode:    chunkstat.Mode(*mode),
		Params:  chunk.Params{Min: *minK << 10, Avg: *avgK << 10, Max: *maxK << 10},
		Algo:    hashing.Algorithm(*algo),
		Workers: *workers,
	}
	if err := opts.Validate(); err != nil { // fail before reading anything
		fmt.Fprintf(stderr, "chunkstat: %v\n", err)
		return 2
	}

	start := time.Now()
	sc, err := scan.Walk(fl.Arg(0), scan.Options{MinSize: *minSize})
	if err != nil {
		fmt.Fprintf(stderr, "chunkstat: %v\n", err)
		return 1
	}
	rep, err := chunkstat.Measure(ctx, sc.Files, opts)
	elapsed := time.Since(start)
	if errors.Is(err, context.Canceled) {
		fmt.Fprintf(stderr, "chunkstat: interrupted after %d files (%s)\n", rep.Files, units.Bytes(rep.TotalBytes))
		return 130
	}
	if err != nil {
		fmt.Fprintf(stderr, "chunkstat: %v\n", err)
		return 1
	}

	errs := append(sc.Errors, rep.Errors...)
	if *verbose {
		for _, e := range errs {
			fmt.Fprintf(stderr, "skipped: %v\n", e)
		}
		for _, c := range rep.Changed {
			fmt.Fprintf(stderr, "changed during scan, skipped: %s\n", c)
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(struct {
			Mode      chunkstat.Mode    `json:"mode"`
			Params    chunk.Params      `json:"params"`
			Algorithm hashing.Algorithm `json:"algorithm"`
			Report    chunkstat.Report  `json:"report"`
			Hardlinks int               `json:"hardlinks_ignored"`
			Skipped   int               `json:"skipped"`
			Millis    int64             `json:"millis"`
		}{opts.Mode, opts.Params, opts.Algo, rep, len(sc.Hardlinks), len(errs), elapsed.Milliseconds()})
		return 0
	}

	sizes := fmt.Sprintf("%d/%d/%d KiB", *minK, *avgK, *maxK)
	if opts.Mode == chunkstat.Fixed {
		sizes = fmt.Sprintf("%d KiB", *avgK)
	}
	fmt.Fprintf(stdout, "%d files, %s\n", rep.Files, units.Bytes(rep.TotalBytes))
	fmt.Fprintf(stdout, "whole-file dedupe: %d unique files, %s stored, %.1f%% saved\n",
		rep.UniqueFiles, units.Bytes(rep.FileStoredBytes), 100*rep.FileSavings())
	fmt.Fprintf(stdout, "%s chunks (%s): %d chunks (avg %s), %d unique, %s stored, %.1f%% saved\n",
		opts.Mode, sizes, rep.Chunks, units.Bytes(rep.AvgChunk()), rep.UniqueChunks,
		units.Bytes(rep.ChunkStoredBytes), 100*rep.ChunkSavings())
	fmt.Fprintf(stdout, "time %v, %d workers, hash %s, %d skipped, %d hardlinks ignored, %d changed during scan\n",
		elapsed.Round(time.Millisecond), rep.Workers, opts.Algo, len(errs), len(sc.Hardlinks), len(rep.Changed))
	return 0
}
