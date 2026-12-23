// Package zips finds zip files that hold nothing new: every file inside also
// exists, byte for byte, as an ordinary file outside any zip.
//
// dupes can't see this, because a zip never equals the files in it. Chunk
// dedupe sees most of it (stored entries appear as runs of the same chunks),
// but "98% of the chunks match" is not an answer to "can I delete it?". So
// this compares whole files, and reports covered only when nothing is left.
package zips

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/pool"
	"github.com/vinaysinghts/doppel/internal/scan"
)

// Zip is the verdict on one zip file.
type Zip struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Files is how many files are inside, not counting folders.
	Files int `json:"files"`
	// Missing lists the files with no identical copy outside.
	Missing      []string `json:"missing,omitempty"`
	MissingBytes int64    `json:"missing_bytes"` // uncompressed
	// Problem says why the zip could not be fully checked.
	Problem string `json:"problem,omitempty"`
}

// Covered reports whether everything in the zip was found outside. Any doubt
// (unreadable, encrypted, changed during the check) means no.
func (z Zip) Covered() bool { return z.Problem == "" && len(z.Missing) == 0 }

// Result is the outcome of Check.
type Result struct {
	Zips      []Zip   `json:"zips"` // sorted by path
	BytesRead int64   `json:"bytes_read"`
	Errors    []error `json:"-"` // files outside that could not be read
}

type key struct {
	size int64
	sum  string
}

// job is one thing to hash: a file outside, or an entry in zips[zip].
type job struct {
	file  scan.File
	entry *zip.File
	zip   int
}

type result struct {
	job
	sum string
	n   int64
	err error
}

// Check splits files into zips and the rest, and looks for every zip entry
// among the rest. Sizes are compared first, so an entry is only decompressed
// if some file outside has its exact size.
func Check(ctx context.Context, files []scan.File, algo hashing.Algorithm, workers int) (Result, error) {
	var res Result
	if _, err := hashing.New(algo); err != nil {
		return res, err
	}
	outside := map[int64][]scan.File{}
	var open []*scan.Stable
	defer func() {
		for _, f := range open {
			if f != nil {
				f.Close()
			}
		}
	}()
	var readers []*zip.Reader
	for _, f := range files {
		if !strings.EqualFold(filepath.Ext(f.Path), ".zip") {
			outside[f.Size] = append(outside[f.Size], f)
			continue
		}
		z := Zip{Path: f.Path, Size: f.Size}
		st, err := scan.OpenStable(f)
		var r *zip.Reader
		if err == nil {
			r, err = zip.NewReader(st, st.Size())
		}
		if err != nil {
			z.Problem = err.Error()
		}
		res.Zips = append(res.Zips, z)
		open, readers = append(open, st), append(readers, r)
	}

	var jobs []job
	wanted := map[int64]bool{}
	for i, r := range readers {
		if r == nil {
			continue
		}
		z := &res.Zips[i]
		for _, e := range r.File {
			if e.FileInfo().IsDir() {
				continue
			}
			z.Files++
			size := int64(e.UncompressedSize64)
			switch {
			case e.Flags&1 != 0:
				z.Problem = "password-protected"
			case !e.Mode().IsRegular() || size < 0 || len(outside[size]) == 0:
				z.miss(e) // a symlink, or no file outside has this size
			default:
				wanted[size] = true
				jobs = append(jobs, job{entry: e, zip: i})
			}
		}
	}
	for size := range wanted {
		for _, f := range outside[size] {
			jobs = append(jobs, job{file: f})
		}
	}

	newWorker := func() func(context.Context, job) result {
		h, _ := hashing.New(algo) // validated above
		return func(ctx context.Context, j job) result {
			r := result{job: j}
			if j.entry == nil {
				r.sum, r.n, r.err = h.File(ctx, j.file)
				return r
			}
			in, err := j.entry.Open()
			if err != nil {
				r.err = err
				return r
			}
			defer in.Close()
			// The size in a zip's directory is only a claim. Read at most one
			// byte more, so a zip bomb can't expand without end.
			size := int64(j.entry.UncompressedSize64)
			r.sum, r.n, r.err = h.Reader(ctx, io.LimitReader(in, size+1))
			if r.err == nil && r.n != size {
				r.err = fmt.Errorf("is not the size the zip says")
			}
			return r
		}
	}
	found := map[key]bool{}
	var entries []result
	err := pool.Run(ctx, jobs, workers, newWorker, func(r result) {
		res.BytesRead += r.n
		switch {
		case errors.Is(r.err, context.Canceled):
		case r.entry != nil:
			entries = append(entries, r)
		case r.err != nil: // can't vouch for this file, so nothing matches it
			res.Errors = append(res.Errors, fmt.Errorf("%s: %w", r.file.Path, r.err))
		default:
			found[key{r.n, r.sum}] = true
		}
	})
	if err != nil {
		return res, err
	}
	for _, r := range entries {
		z := &res.Zips[r.zip]
		if r.err != nil {
			z.Problem = fmt.Sprintf("damaged: %s: %v", r.entry.Name, r.err)
		} else if !found[key{r.n, r.sum}] {
			z.miss(r.entry)
		}
	}
	for i, st := range open {
		if z := &res.Zips[i]; st != nil && z.Problem == "" {
			if err := st.Check(st.Size()); err != nil {
				z.Problem = err.Error()
			}
		}
		sort.Strings(res.Zips[i].Missing)
	}
	sort.Slice(res.Zips, func(i, j int) bool { return res.Zips[i].Path < res.Zips[j].Path })
	return res, nil
}

func (z *Zip) miss(e *zip.File) {
	z.Missing = append(z.Missing, e.Name)
	z.MissingBytes += int64(e.UncompressedSize64)
}
