// Command segbench measures durable writes to the segment log: how many
// fsyncs group commit saves, and what it does to throughput and latency.
//
//	segbench [-dir DIR] [-writers 1,4,16,64] [-n 4000] [-size 16] [-json]
//
// Every Put waits until its record is on disk. Run it on the disk you care
// about: -dir decides which filesystem is measured.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vinaysinghts/doppel/internal/segment"
)

type result struct {
	Writers      int     `json:"writers"`
	Puts         int     `json:"puts"`
	Fsyncs       int64   `json:"fsyncs"`
	PutsPerFsync float64 `json:"puts_per_fsync"`
	Seconds      float64 `json:"seconds"`
	PutsPerSec   float64 `json:"puts_per_sec"`
	MBPerSec     float64 `json:"mb_per_sec"`
	P50ms        float64 `json:"p50_ms"`
	P99ms        float64 `json:"p99_ms"`
	P999ms       float64 `json:"p999_ms"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("segbench", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("dir", "", "parent folder for test logs (default: system temp)")
	writersFlag := fl.String("writers", "1,4,16,64", "comma-separated writer counts")
	n := fl.Int("n", 4000, "Puts per run (p99.9 needs 10000+ to mean much)")
	sizeKiB := fl.Int("size", 16, "record size in KiB (FastCDC 4/16/128 averages ~22)")
	asJSON := fl.Bool("json", false, "JSON output")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	var writers []int
	for _, s := range strings.Split(*writersFlag, ",") {
		w, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || w < 1 {
			fmt.Fprintf(stderr, "segbench: bad -writers value %q\n", s)
			return 2
		}
		writers = append(writers, w)
	}
	if *n < 1 || *sizeKiB < 1 || *sizeKiB*1024 > segment.MaxRecord {
		fmt.Fprintln(stderr, "segbench: -n and -size must be positive, size at most 64 MiB")
		return 2
	}

	var results []result
	for _, w := range writers {
		r, err := bench(ctx, *dir, w, *n, *sizeKiB*1024)
		if err != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(stderr, "segbench: interrupted")
				return 130
			}
			fmt.Fprintf(stderr, "segbench: %v\n", err)
			return 1
		}
		results = append(results, r)
		if !*asJSON {
			if len(results) == 1 {
				fmt.Fprintf(stdout, "%d Puts of %d KiB each, every Put waits for fsync\n\n", *n, *sizeKiB)
				fmt.Fprintf(stdout, "%7s %8s %10s %9s %8s %9s %9s %9s\n", "writers", "fsyncs", "puts/fsync", "puts/s", "MB/s", "p50 ms", "p99 ms", "p99.9 ms")
			}
			fmt.Fprintf(stdout, "%7d %8d %10.1f %9.0f %8.1f %9.2f %9.2f %9.2f\n",
				r.Writers, r.Fsyncs, r.PutsPerFsync, r.PutsPerSec, r.MBPerSec, r.P50ms, r.P99ms, r.P999ms)
		}
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(results)
	}
	return 0
}

func bench(ctx context.Context, parent string, writers, n, size int) (result, error) {
	if parent != "" {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return result{}, err
		}
	}
	dir, err := os.MkdirTemp(parent, "segbench-")
	if err != nil {
		return result{}, err
	}
	defer os.RemoveAll(dir)
	l, _, err := segment.Open(dir, segment.Options{})
	if err != nil {
		return result{}, err
	}
	defer l.Close()

	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i * 7)
	}
	fp := sha256.Sum256(data) // same record every time: we're timing the disk, not hashing

	jobs := make(chan struct{})
	lat := make([][]time.Duration, writers)
	errs := make(chan error, writers)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for range jobs {
				t0 := time.Now()
				if _, err := l.Put(fp, data); err != nil {
					errs <- err
					return
				}
				lat[w] = append(lat[w], time.Since(t0))
			}
		}(w)
	}
feed:
	for i := 0; i < n; i++ {
		select {
		case jobs <- struct{}{}:
		case err := <-errs:
			close(jobs)
			wg.Wait()
			return result{}, err
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(start)
	if ctx.Err() != nil {
		return result{}, ctx.Err()
	}
	select {
	case err := <-errs:
		return result{}, err
	default:
	}

	var all []time.Duration
	for _, l := range lat {
		all = append(all, l...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	pct := func(p float64) float64 { return float64(all[int(p*float64(len(all)-1))]) / 1e6 }
	st := l.Stats()
	return result{
		Writers:      writers,
		Puts:         n,
		Fsyncs:       st.Syncs,
		PutsPerFsync: float64(n) / float64(max(st.Syncs, 1)),
		Seconds:      elapsed.Seconds(),
		PutsPerSec:   float64(n) / elapsed.Seconds(),
		MBPerSec:     float64(n) * float64(size) / elapsed.Seconds() / 1e6,
		P50ms:        pct(0.50),
		P99ms:        pct(0.99),
		P999ms:       pct(0.999),
	}, nil
}
