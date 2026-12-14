// Package dupes finds files with identical content.
//
// Pipeline (week 1, single-threaded on purpose so week 2 has a baseline):
//  1. group files by size — files of different sizes cannot be identical
//  2. hash only files that share a size with at least one other file
//  3. group by hash; any group with 2+ paths is a duplicate set
package dupes

import (
	"fmt"
	"sort"

	"github.com/vinaysinghts/doppel/internal/scan"
)

// HashFunc returns a content fingerprint and the bytes read. Injected so tests
// can count calls and week 2 can swap in a concurrent or partial hasher.
type HashFunc func(path string) (string, int64, error)

// Group is a set of files with identical content.
type Group struct {
	Size  int64    `json:"size"`
	Hash  string   `json:"sha256"`
	Paths []string `json:"paths"`
}

// Wasted is the bytes that would be freed by keeping one copy.
func (g Group) Wasted() int64 { return g.Size * int64(len(g.Paths)-1) }

// Stats records what the run did; these numbers feed benchmarks and interview stories.
type Stats struct {
	FilesScanned int   `json:"files_scanned"` // files considered
	Candidates   int   `json:"candidates"`    // files that shared a size with another file
	Hashed       int   `json:"hashed"`        // files successfully hashed
	BytesHashed  int64 `json:"bytes_hashed"`  // bytes read while hashing
	Groups       int   `json:"groups"`        // duplicate sets found
	WastedBytes  int64 `json:"wasted_bytes"`  // bytes recoverable by deleting extra copies
}

// Result is the outcome of Find.
type Result struct {
	Groups []Group
	Stats  Stats
	Errors []error // per-file hash errors; never fatal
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

// Find returns duplicate groups, largest waste first.
func Find(files []scan.File, hash HashFunc) Result {
	var res Result
	res.Stats.FilesScanned = len(files)

	for size, candidates := range BySize(files) {
		res.Stats.Candidates += len(candidates)
		byHash := make(map[string][]string)
		for _, f := range candidates {
			sum, n, err := hash(f.Path)
			res.Stats.BytesHashed += n
			if err != nil {
				res.Errors = append(res.Errors, fmt.Errorf("%s: %w", f.Path, err))
				continue
			}
			res.Stats.Hashed++
			byHash[sum] = append(byHash[sum], f.Path)
		}
		for sum, paths := range byHash {
			if len(paths) < 2 {
				continue
			}
			sort.Strings(paths)
			g := Group{Size: size, Hash: sum, Paths: paths}
			res.Groups = append(res.Groups, g)
			res.Stats.Groups++
			res.Stats.WastedBytes += g.Wasted()
		}
	}

	// Map iteration order is random in Go; sort so output is deterministic.
	sort.Slice(res.Groups, func(i, j int) bool {
		wi, wj := res.Groups[i].Wasted(), res.Groups[j].Wasted()
		if wi != wj {
			return wi > wj
		}
		return res.Groups[i].Paths[0] < res.Groups[j].Paths[0]
	})
	return res
}
