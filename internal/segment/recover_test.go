package segment

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Recovery must tell an unfinished write from damage, keep every readable
// record, and take new ones, whatever happened to the last segment.
func TestRecovery(t *testing.T) {
	const n = 6
	src, offs := writeRecords(t, t.TempDir(), n)
	full, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	end := offs[n]
	atEnd := Position{Segment: 1, Offset: end}

	for _, c := range []struct {
		name    string
		durable Position
		hurt    func(b []byte) []byte
		lost    []int // records
		cut     int64
		damaged []Damage
	}{
		{"nothing wrong", atEnd, func(b []byte) []byte { return b }, nil, 0, nil},
		{"end cut off", Position{}, func(b []byte) []byte { return b[:end-10] }, []int{5}, end - 10 - offs[5], nil},
		{"data of a middle record", Position{}, func(b []byte) []byte { b[offs[2]+headerSize] ^= 1; return b },
			[]int{2}, 0, []Damage{{1, offs[2], offs[3] - offs[2], false}}},
		{"length of a middle record", atEnd, func(b []byte) []byte { b[offs[2]+4] ^= 1; return b },
			[]int{2}, 0, []Damage{{1, offs[2], offs[3] - offs[2], true}}},
		{"huge length", atEnd, func(b []byte) []byte { b[offs[2]+7] ^= 0x80; return b },
			[]int{2}, 0, []Damage{{1, offs[2], offs[3] - offs[2], true}}},
		{"magic of the first record", atEnd, func(b []byte) []byte { b[0] ^= 1; return b },
			[]int{0}, 0, []Damage{{1, 0, offs[1], true}}},
		{"two neighbours", atEnd, func(b []byte) []byte { clear(b[offs[2]:offs[4]]); return b },
			[]int{2, 3}, 0, []Damage{{1, offs[2], offs[4] - offs[2], true}}},
		{"two apart", Position{1, offs[3]}, func(b []byte) []byte { b[offs[1]+headerSize] ^= 1; b[offs[3]+headerSize] ^= 1; return b },
			[]int{1, 3}, 0, []Damage{{1, offs[1], offs[2] - offs[1], true}, {1, offs[3], offs[4] - offs[3], false}}},
		// The file has its full size but the last data never got to the disk.
		{"last data zero, nothing known", Position{}, func(b []byte) []byte { clear(b[offs[5]+headerSize:]); return b },
			[]int{5}, end - offs[5], nil},
		{"last data zero, after the checkpoint", Position{1, offs[5]}, func(b []byte) []byte { clear(b[offs[5]+headerSize:]); return b },
			[]int{5}, end - offs[5], nil},
		// The same bytes, but the checkpoint proves that they were once complete.
		{"last data zero, before the checkpoint", atEnd, func(b []byte) []byte { clear(b[offs[5]+headerSize:]); return b },
			[]int{5}, 0, []Damage{{1, offs[5], end - offs[5], true}}},
		{"damaged, then an unfinished write", Position{1, offs[5]}, func(b []byte) []byte { clear(b[offs[4]:]); return b },
			[]int{4, 5}, end - offs[5], []Damage{{1, offs[4], offs[5] - offs[4], true}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, segName(1))
			before := c.hurt(append([]byte(nil), full...))
			if err := os.WriteFile(path, before, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Open(dir, Options{Strict: true, Durable: c.durable}); errors.Is(err, ErrCorrupt) != (len(c.damaged) > 0) {
				t.Fatalf("Strict Open = %v", err)
			}
			if err := os.WriteFile(path, before, 0o644); err != nil {
				t.Fatal(err)
			}

			l, rec := mustOpen(t, dir, Options{Durable: c.durable})
			if rec.TailRecords != n-len(c.lost) || rec.TruncatedBytes != c.cut || len(rec.Damaged) != len(c.damaged) {
				t.Fatalf("recovery %+v, want %d records, %d cut, damage %+v", rec, n-len(c.lost), c.cut, c.damaged)
			}
			for i, d := range c.damaged {
				if rec.Damaged[i] != d {
					t.Errorf("damage %d is %+v, want %+v", i, rec.Damaged[i], d)
				}
			}
			for _, i := range c.lost {
				if _, err := l.Put(fpOf(payload(i)), payload(i)); err != nil {
					t.Fatal(err)
				}
			}
			l.Close()

			// Now every record is there again, and the damage isn't news.
			l, rec = mustOpen(t, dir, Options{})
			defer l.Close()
			if len(rec.Damaged) != 0 || rec.TruncatedBytes != 0 {
				t.Errorf("second Open: %+v", rec)
			}
			found := map[Fingerprint]bool{}
			bad, err := l.Scan(func(loc Location, fp Fingerprint) error { found[fp] = true; return nil })
			if err != nil || len(found) != n || len(bad) != len(c.damaged) {
				t.Errorf("found %d records, damage %+v, %v", len(found), bad, err)
			}
		})
	}
}

// A backup of a doppel store has records inside its chunks. If such a chunk is
// damaged, the records in it must not be taken for the log's own.
func TestRecoveryIgnoresRecordsInsideChunks(t *testing.T) {
	inner := payload(7)
	fp := fpOf(inner)
	outer := append([]byte("header of a segment file"), encode(nil, &fp, inner)...)
	outer = append(outer, "the rest"...)
	dir := t.TempDir()
	l, _ := mustOpen(t, dir, Options{})
	loc, _ := l.Put(fpOf(outer), outer)
	l.Put(fpOf(payload(1)), payload(1))
	l.Close()
	path := filepath.Join(dir, segName(1))
	b, _ := os.ReadFile(path)
	b[loc.Offset+headerSize] ^= 1
	os.WriteFile(path, b, 0o644)

	l, rec := mustOpen(t, dir, Options{})
	defer l.Close()
	if want := (Damage{1, 0, int64(headerSize + len(outer)), false}); rec.TailRecords != 1 || len(rec.Damaged) != 1 || rec.Damaged[0] != want {
		t.Fatalf("recovery %+v, want one record and %+v", rec, want)
	}
}

// Records that a killed process left in the page cache are made durable
// before anyone can depend on them.
func TestOpenMakesFoundRecordsDurable(t *testing.T) {
	path, offs := writeRecords(t, t.TempDir(), 3)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, c := range []struct {
		durable Position
		syncs   int
	}{{Position{}, 1}, {Position{1, offs[2]}, 1}, {Position{1, offs[3]}, 0}} {
		syncs := 0
		l := &Log{dir: filepath.Dir(path), files: map[uint32]*os.File{1: f}, order: []uint32{1}, activeID: 1, active: f,
			syncFile: func(*os.File) error { syncs++; return nil }}
		if err := l.recoverTail(&Recovery{}, c.durable); err != nil || syncs != c.syncs {
			t.Errorf("durable to %+v: %d fsyncs, want %d (%v)", c.durable, syncs, c.syncs, err)
		}
	}
}

// Any single damaged byte costs at most the record it is in.
func FuzzRecovery(f *testing.F) {
	f.Add(uint32(0), byte(1))
	f.Add(uint32(500), byte(255))
	var full []byte
	const n = 8
	for i := range n {
		fp := fpOf(payload(i))
		full = append(full, encode(nil, &fp, payload(i))...)
	}
	f.Fuzz(func(t *testing.T, at uint32, x byte) {
		if x == 0 {
			t.Skip()
		}
		b := append([]byte(nil), full...)
		b[at%uint32(len(b))] ^= x
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, segName(1)), b, 0o644); err != nil {
			t.Fatal(err)
		}
		l, rec := mustOpen(t, dir, Options{Durable: Position{1, int64(len(b))}})
		defer l.Close()
		if rec.TailRecords != n-1 || rec.TruncatedBytes != 0 || len(rec.Damaged) != 1 {
			t.Fatalf("byte %d ^ %d: %+v", at%uint32(len(b)), x, rec)
		}
	})
}
