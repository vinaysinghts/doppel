package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vinaysinghts/doppel/internal/practice"
	"github.com/vinaysinghts/doppel/internal/units"
)

// markerName marks a folder made by testdata, and holds what is needed to
// change it again. testdata never touches a folder without it.
const markerName = practice.Marker

type testFolder struct {
	Seed uint64 `json:"seed"`
	Day  int    `json:"day"` // how often -change ran
}

// maker writes test files and counts what a perfect dedupe would store.
type maker struct {
	dir    string
	rng    *rand.Rand
	files  []string // relative paths
	total  int64    // bytes written
	unique int64    // bytes that exist nowhere else
	whole  int64    // bytes in files that are not exact copies
	n      int
}

func (m *maker) random(n int) []byte {
	b := make([]byte, n)
	for i := 0; i+8 <= n; i += 8 {
		v := m.rng.Uint64()
		for k := 0; k < 8; k++ {
			b[i+k] = byte(v >> (8 * k))
		}
	}
	for i := n &^ 7; i < n; i++ {
		b[i] = byte(m.rng.Uint32())
	}
	return b
}

func (m *maker) newPath() string {
	kinds := []string{"documents", "photos", "projects/app", "projects/lib/src", "mail"}
	ext := []string{".pdf", ".jpg", ".bin", ".txt", ".eml"}
	k := m.rng.IntN(len(kinds))
	m.n++
	return fmt.Sprintf("%s/%02d/file-%05d%s", kinds[k], m.rng.IntN(12)+1, m.n, ext[k])
}

func (m *maker) write(rel string, b []byte) error {
	p := filepath.Join(m.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o644)
}

func (m *maker) read(rel string) ([]byte, error) {
	return os.ReadFile(filepath.Join(m.dir, filepath.FromSlash(rel)))
}

// size picks a file size as real folders have them: many small, few large.
func (m *maker) size(most int64) int {
	lo, hi := math.Log(1<<10), math.Log(float64(max(2<<10, min(most, 16<<20))))
	return int(math.Exp(lo + (hi-lo)*m.rng.Float64()))
}

// insert puts a few new bytes in the middle, which shifts everything after
// them: the case that content-defined chunking exists for.
func (m *maker) insert(b []byte) []byte {
	at, extra := m.rng.IntN(len(b)+1), m.random(20+m.rng.IntN(200))
	m.unique += int64(len(extra))
	return bytes.Join([][]byte{b[:at], extra, b[at:]}, nil)
}

func (m *maker) add(b []byte) error {
	rel := m.newPath()
	m.files = append(m.files, rel)
	m.total += int64(len(b))
	return m.write(rel, b)
}

// testdata makes a folder to try backups on, with a known answer.
func testdata(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("testdata", flag.ContinueOnError)
	fl.SetOutput(stderr)
	to := fl.String("to", "", "folder to make, or with -change, to change")
	size := fl.String("size", "500MiB", "how much to write")
	copies := fl.Int("copies", 20, "percent of files that are exact copies of another")
	edited := fl.Int("edited", 20, "percent of files that are another file with a few bytes inserted")
	seed := fl.Uint64("seed", 1, "the same seed makes the same folder")
	lf := addLogFlags(fl)
	change := fl.Int("change", 0, "change this percent of the files, like a day of work")
	add := fl.String("add", "", "add this much new data to a folder made earlier")
	if err := fl.Parse(args); err != nil || (*add != "" && *change > 0) || *to == "" || fl.NArg() != 0 || *copies < 0 || *edited < 0 || *copies+*edited > 95 || *change < 0 || *change > 100 {
		fmt.Fprintln(stderr, "usage: doppel testdata -to DIR [-size 500MiB] [-copies 20] [-edited 20] [-seed 1]\n       doppel testdata -to DIR -change 5 | -add 50MiB")
		return 2
	}
	logger, closeLog, err := lf.newLogger(stderr, "testdata")
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 2
	}
	defer closeLog()
	if *add != "" {
		var n int64
		if n, err = parseSize(*add); err == nil {
			err = addTestdata(*to, n, *copies, *edited, stdout, logger)
		}
	} else if *change > 0 {
		err = changeTestdata(*to, *change, stdout, logger)
	} else {
		var n int64
		if n, err = parseSize(*size); err == nil {
			err = makeTestdata(*to, n, *copies, *edited, *seed, stdout, logger)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	return 0
}

// fill adds files until size bytes are written.
func (m *maker) fill(size int64, copies, edited int) (exact, similar int, err error) {
	for m.total < size {
		r := m.rng.IntN(100)
		if len(m.files) > 0 && r < copies+edited {
			b, err := m.read(m.files[m.rng.IntN(len(m.files))])
			if err != nil {
				return exact, similar, err
			}
			if r < copies {
				exact++
			} else {
				b = m.insert(b)
				m.whole += int64(len(b))
				similar++
			}
			if err := m.add(b); err != nil {
				return exact, similar, err
			}
			continue
		}
		b := m.random(m.size(size / 20))
		m.unique += int64(len(b))
		m.whole += int64(len(b))
		if err := m.add(b); err != nil {
			return exact, similar, err
		}
	}
	return exact, similar, nil
}

func room(dir string, size int64) error {
	if free := diskFree(dir); free >= 0 && size > free/2 {
		return fmt.Errorf("%s is more than half of the free space (%s)", units.Bytes(size), units.Bytes(free))
	}
	return nil
}

func makeTestdata(dir string, size int64, copies, edited int, seed uint64, stdout io.Writer, logger *slog.Logger) error {
	if old, err := os.ReadDir(dir); err == nil && len(old) > 0 {
		return fmt.Errorf("%s is not empty; pick a new folder", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := room(dir, size); err != nil {
		return err
	}
	m := &maker{dir: dir, rng: rand.New(rand.NewPCG(seed, 0))}
	exact, similar, err := m.fill(size, copies, edited)
	if err != nil {
		return err
	}
	if err := saveMarker(dir, testFolder{Seed: seed}); err != nil {
		return err
	}
	logger.Info("testdata finished", "files", len(m.files), "bytes", m.total, "whole_bytes", m.whole, "unique_bytes", m.unique)
	pct := func(n int64) float64 { return 100 * (1 - float64(n)/float64(m.total)) }
	fmt.Fprintf(stdout, "made %d files, %s, in %s (%d exact copies, %d with a few bytes inserted)\n\n", len(m.files), units.Bytes(m.total), dir, exact, similar)
	fmt.Fprintf(stdout, "what dedupe should find:\n")
	fmt.Fprintf(stdout, "  whole files only:   %s to store, %.1f%% saved\n", units.Bytes(m.whole), pct(m.whole))
	fmt.Fprintf(stdout, "  perfect chunking:   %s to store, %.1f%% saved (no real chunker reaches this)\n", units.Bytes(m.unique), pct(m.unique))
	fmt.Fprintf(stdout, "\nnext: doppel ingest -store STORE %s\nthen: doppel testdata -to %s -change 5, and ingest again\n", dir, dir)
	return nil
}

// openTestdata starts the next day of a folder made earlier.
func openTestdata(dir string) (*maker, testFolder, error) {
	b, err := os.ReadFile(filepath.Join(dir, markerName))
	var t testFolder
	if err != nil || json.Unmarshal(b, &t) != nil {
		return nil, t, fmt.Errorf("%s was not made by doppel testdata, so it is not changed", dir)
	}
	t.Day++
	m := &maker{dir: dir, rng: rand.New(rand.NewPCG(t.Seed, uint64(t.Day))), n: t.Day * 100_000}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error { // in a fixed order
		if err != nil || !d.Type().IsRegular() || d.Name() == markerName {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		m.files = append(m.files, filepath.ToSlash(rel))
		return err
	})
	return m, t, err
}

func addTestdata(dir string, size int64, copies, edited int, stdout io.Writer, logger *slog.Logger) error {
	m, t, err := openTestdata(dir)
	if err != nil {
		return err
	}
	if err := room(dir, size); err != nil {
		return err
	}
	had := len(m.files)
	if _, _, err := m.fill(size, copies, edited); err != nil {
		return err
	}
	if err := saveMarker(dir, t); err != nil {
		return err
	}
	added := len(m.files) - had
	logger.Info("testdata finished", "day", t.Day, "added", added, "bytes", m.total, "unique_bytes", m.unique)
	fmt.Fprintf(stdout, "day %d: %d new files, %s, of which %s exist nowhere else yet\n", t.Day, added, units.Bytes(m.total), units.Bytes(m.unique))
	return nil
}

func changeTestdata(dir string, percent int, stdout io.Writer, logger *slog.Logger) error {
	m, t, err := openTestdata(dir)
	if err != nil {
		return err
	}
	if len(m.files) == 0 {
		return fmt.Errorf("%s holds no files", dir)
	}
	n := max(1, len(m.files)*percent/100)
	m.rng.Shuffle(len(m.files), func(i, j int) { m.files[i], m.files[j] = m.files[j], m.files[i] })
	var appended, inserted, renamed, deleted, added int
	for _, rel := range m.files[:n] {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		switch r := m.rng.IntN(10); {
		case r < 4:
			b, err := m.read(rel)
			if err != nil {
				return err
			}
			more := m.random(1 + len(b)/20)
			m.unique += int64(len(more))
			appended++
			if err := m.write(rel, append(b, more...)); err != nil {
				return err
			}
		case r < 8:
			b, err := m.read(rel)
			if err != nil {
				return err
			}
			inserted++
			if err := m.write(rel, m.insert(b)); err != nil {
				return err
			}
		case r < 9:
			renamed++
			if err := os.Rename(p, strings.TrimSuffix(p, filepath.Ext(p))+fmt.Sprintf("-day%d", t.Day)+filepath.Ext(p)); err != nil {
				return err
			}
		default:
			deleted++
			if err := os.Remove(p); err != nil {
				return err
			}
		}
	}
	for ; added < (n+3)/4; added++ {
		b := m.random(m.size(1 << 20))
		m.unique += int64(len(b))
		if err := m.add(b); err != nil {
			return err
		}
	}
	if err := saveMarker(dir, t); err != nil {
		return err
	}
	logger.Info("testdata finished", "day", t.Day, "appended", appended, "inserted", inserted, "renamed", renamed, "deleted", deleted, "added", added, "unique_bytes", m.unique)
	fmt.Fprintf(stdout, "day %d: %d files appended to, %d with bytes inserted, %d renamed, %d deleted, %d new\n", t.Day, appended, inserted, renamed, deleted, added)
	fmt.Fprintf(stdout, "truly new data: %s. A backup stores somewhat more: whole chunks around each change.\n", units.Bytes(m.unique))
	return nil
}

func saveMarker(dir string, t testFolder) error {
	b, _ := json.Marshal(t)
	return os.WriteFile(filepath.Join(dir, markerName), b, 0o644)
}

// parseSize reads "500MB", "2GiB" or a number of bytes.
func parseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	mult := int64(1)
	for _, u := range []struct {
		name string
		n    int64
	}{{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"GIB", 1 << 30}, {"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}} {
		if strings.HasSuffix(t, u.name) {
			t, mult = strings.TrimSpace(strings.TrimSuffix(t, u.name)), u.n
			break
		}
	}
	n, err := strconv.ParseFloat(t, 64)
	if err != nil || n <= 0 || n*float64(mult) > 1<<50 {
		return 0, fmt.Errorf("size %q is not like 500MB or 2GiB", s)
	}
	return int64(n * float64(mult)), nil
}
