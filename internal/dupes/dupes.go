// Package dupes finds files with identical content.
//
// Pipeline:
//  1. group files by size — files of different sizes cannot be identical
//  2. hash only files that share a size with at least one other file,
//     in parallel across a pool of workers (week 2)
//  3. group by (size, hash); any group with 2+ paths is a duplicate set
package dupes

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"

	"github.com/vinaysinghts/doppel/internal/scan"
)

// HashFunc returns a content fingerprint and the bytes read. It must stop
// promptly when ctx is cancelled, and return an error wrapping
// scan.ErrChanged if the file changed since f.State was recorded.
type HashFunc func(ctx context.Context, f scan.File) (string, int64, error)

// Options controls how Find runs.
type Options struct {
	// Workers is how many files are hashed at once. <= 0 means one per CPU.
	Workers int
	// NewHash is called once per worker. Each worker gets its own HashFunc, so
	// a hasher that reuses a buffer never shares it between goroutines.
	NewHash func() HashFunc
}

// Group is a set of files with identical content.
type Group struct {
	Size  int64    `json:"size"`
	Hash  string   `json:"hash"` // hex digest; algorithm is reported once per run
	Paths []string `json:"paths"`
}

// Wasted is the bytes that would be freed by keeping one copy.
func (g Group) Wasted() int64 { return g.Size * int64(len(g.Paths)-1) }

// Stats records what the run did; these numbers feed benchmarks and interview stories.
type Stats struct {
	FilesScanned int   `json:"files_scanned"`       // files considered
	Candidates   int   `json:"candidates"`          // files that shared a size with another file
	Hashed       int   `json:"hashed"`              // files successfully hashed
	BytesHashed  int64 `json:"bytes_hashed"`        // bytes read while hashing
	Groups       int   `json:"groups"`              // duplicate sets found
	WastedBytes  int64 `json:"wasted_bytes"`        // bytes recoverable by deleting extra copies
	Workers      int   `json:"workers"`             // hashing goroutines used
	Changed      int   `json:"changed_during_scan"` // modified mid-scan, skipped
}

// Result is the outcome of Find.
type Result struct {
	Groups []Group
	Stats  Stats
	Errors []error // per-file hash errors; never fatal
	// Changed lists files modified while the scan ran. Their hashes can't be
	// trusted, so they are left out of every group rather than reported.
	Changed []string
}

// BySize groups files by size and drops sizes held by only one file.
func BySize(files []scan.File) map[int64][]scan.File {
	all := make(map[int64][]scan.File)
	for _, f := range files {
		all[f.Size] = append(all[f.Size], f)
	}
	for size, fs := range all {
		if len(fs) < 2 {
			delete(all, size)
		}
	}
	return all
}

// hashResult is what a worker sends back for one file.
type hashResult struct {
	file scan.File
	sum  string
	n    int64
	err  error
}

// groupKey groups by size as well as hash, so a group never mixes sizes.
type groupKey struct {
	size int64
	sum  string
}

// Find hashes candidate files in parallel and returns duplicate groups, largest
// waste first. If ctx is cancelled it stops early and returns ctx.Err() with
// whatever was finished so far.
//
// Concurrency shape (fan-out / fan-in):
//
//	producer ──jobs──▶ N workers ──results──▶ collector (this goroutine)
//
// Only the collector touches the maps and Stats, so they need no mutex.
func Find(ctx context.Context, files []scan.File, opts Options) (Result, error) {
	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
	}

	var res Result
	res.Stats.FilesScanned = len(files)
	res.Stats.Workers = workers

	var candidates []scan.File
	for _, fs := range BySize(files) {
		candidates = append(candidates, fs...)
	}
	res.Stats.Candidates = len(candidates)

	jobs := make(chan scan.File)
	results := make(chan hashResult, workers)

	// Producer: feeds jobs until done or cancelled, then closes jobs so the
	// workers' range loops end. The sender closes a channel, never a receiver.
	go func() {
		defer close(jobs)
		for _, f := range candidates {
			select {
			case jobs <- f:
			case <-ctx.Done():
				return
			}
		}
	}()

	// Workers: each owns one HashFunc (and so one buffer) for its lifetime.
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hash := opts.NewHash()
			for f := range jobs {
				sum, n, err := hash(ctx, f)
				results <- hashResult{file: f, sum: sum, n: n, err: err}
			}
		}()
	}

	// Closer: once every worker has exited, no one can send on results again,
	// so it is safe to close it and end the collector's range loop.
	go func() {
		wg.Wait()
		close(results)
	}()

	// Collector: the single writer for byKey and Stats. It always drains
	// results to the end, so workers can never block forever on a send.
	byKey := make(map[groupKey][]string)
	for r := range results {
		res.Stats.BytesHashed += r.n
		if errors.Is(r.err, scan.ErrChanged) {
			res.Stats.Changed++
			res.Changed = append(res.Changed, r.file.Path)
			continue
		}
		if r.err != nil {
			if !errors.Is(r.err, context.Canceled) && !errors.Is(r.err, context.DeadlineExceeded) {
				res.Errors = append(res.Errors, fmt.Errorf("%s: %w", r.file.Path, r.err))
			}
			continue
		}
		res.Stats.Hashed++
		k := groupKey{size: r.file.Size, sum: r.sum}
		byKey[k] = append(byKey[k], r.file.Path)
	}

	for k, paths := range byKey {
		if len(paths) < 2 {
			continue
		}
		// Workers finish in any order, so paths arrive in any order: sort.
		sort.Strings(paths)
		g := Group{Size: k.size, Hash: k.sum, Paths: paths}
		res.Groups = append(res.Groups, g)
		res.Stats.Groups++
		res.Stats.WastedBytes += g.Wasted()
	}
	sort.Slice(res.Groups, func(i, j int) bool {
		wi, wj := res.Groups[i].Wasted(), res.Groups[j].Wasted()
		if wi != wj {
			return wi > wj
		}
		return res.Groups[i].Paths[0] < res.Groups[j].Paths[0]
	})
	sort.Strings(res.Changed)
	return res, ctx.Err()
}
