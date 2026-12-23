package segment

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"unsafe"
)

// 8 bytes of padding per index entry is 13% of the index.
func TestLocationHasNoPadding(t *testing.T) {
	if n := unsafe.Sizeof(Location{}); n != 16 {
		t.Fatalf("Location is %d bytes, want 16: order the fields by size", n)
	}
}

type seen struct {
	good []Location
	bad  []Location
}

func checkAll(t *testing.T, l *Log) seen {
	t.Helper()
	var s seen
	var buf []byte
	segs, err := l.Segments()
	if err != nil {
		t.Fatal(err)
	}
	for _, sg := range segs {
		buf, err = l.CheckSegment(sg.ID, buf, func(loc Location, fp Fingerprint, data []byte, err error) error {
			if err != nil {
				if !errors.Is(err, ErrCorrupt) {
					t.Errorf("damage reported as %v", err)
				}
				s.bad = append(s.bad, loc)
				return nil
			}
			if len(data) != int(loc.Length) || fp != testFP(data) {
				t.Errorf("wrong data at %+v", loc)
			}
			s.good = append(s.good, loc)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func testFP(data []byte) (fp Fingerprint) {
	for i, b := range data {
		fp[i%len(fp)] ^= b
	}
	return fp
}

func TestCheckSegment(t *testing.T) {
	dir := t.TempDir()
	open := func() *Log {
		l, _, err := Open(dir, Options{MaxSegmentBytes: 3 << 20})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := open()
	rng := rand.New(rand.NewSource(1))
	var locs []Location
	// Sizes around the window, including empty and larger than it.
	for _, n := range []int{0, 1, 100_000, checkWindow - headerSize, checkWindow, checkWindow + 1, 2_500_000, 5, 40_000, 40_000, 40_000, 40_000, 900_000} {
		data := make([]byte, n)
		rng.Read(data)
		if n == 40_000 { // chunk data that contains a valid record, as in a backup of a store
			fp := testFP(data[:9])
			copy(data[20_000:], encode(nil, &fp, data[:9]))
		}
		loc, err := l.Put(testFP(data), data)
		if err != nil {
			t.Fatal(err)
		}
		locs = append(locs, loc)
	}
	l.Seal() // so that reopening doesn't cut damage off as a torn tail
	s := checkAll(t, l)
	if fmt.Sprint(s.good) != fmt.Sprint(locs) || len(s.bad) != 0 {
		t.Fatalf("clean log: %d good, %d bad", len(s.good), len(s.bad))
	}
	l.Close()

	victim := locs[9] // one of the 40,000-byte records, valid records on both sides
	path := filepath.Join(dir, segName(victim.Segment))
	clean, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, at := range map[string]int64{
		"data":        headerSize + 30_000,
		"fingerprint": 20,
		"magic":       0,
		"length":      5,
	} {
		b := bytes.Clone(clean)
		b[victim.Offset+at] ^= 0x10
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		l := open()
		s := checkAll(t, l)
		l.Close()
		if len(s.bad) == 0 || s.bad[0].Offset != victim.Offset {
			t.Errorf("%s: damage not reported at the record: %v", name, s.bad)
		}
		found := map[Location]bool{}
		for _, loc := range s.good {
			found[loc] = true
		}
		for _, loc := range locs {
			if found[loc] == (loc == victim) {
				t.Errorf("%s: record %+v found=%v", name, loc, found[loc])
			}
		}
		if name == "data" && len(s.good) != len(locs)-1 {
			t.Errorf("%s: a record inside chunk data was taken for a real one", name)
		}
	}

	// Cut short in the middle of the last record.
	os.WriteFile(path, clean[:len(clean)-10], 0o644)
	l = open()
	defer l.Close()
	s = checkAll(t, l)
	found := map[Location]bool{}
	for _, loc := range s.good {
		found[loc] = true
	}
	var lost []Location
	for _, loc := range locs {
		if !found[loc] {
			lost = append(lost, loc)
		}
	}
	if len(lost) != 1 || len(s.bad) == 0 || s.bad[0].Offset != lost[0].Offset {
		t.Errorf("short file: lost %v, reported %v", lost, s.bad)
	}
}
