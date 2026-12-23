package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/vinaysinghts/doppel/internal/segment"
)

// A damaged chunk must be forgotten, so that storing it again writes a good
// copy instead of being deduplicated against bytes nobody can read.
func TestDamagedChunkHeals(t *testing.T) {
	for _, keepCheckpoint := range []bool{true, false} {
		dir := t.TempDir()
		s, _ := mustOpen(t, dir)
		putN(t, s, 0, 10)
		loc, _ := s.Lookup(Fingerprint(chunk(4)))
		s.Close()
		flipByte(t, dir, "seg-00000001.log", loc.Offset+RecordHeader+5)
		if !keepCheckpoint {
			os.Remove(filepath.Join(dir, ckptName))
		}

		s, rep := mustOpen(t, dir)
		if len(rep.Damaged) != 1 || rep.Damaged[0].WasDurable != keepCheckpoint || rep.Entries != 9 {
			t.Fatalf("checkpoint %v: %+v", keepCheckpoint, rep)
		}
		if _, err := s.Get(Fingerprint(chunk(4))); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get of the damaged chunk: %v", err)
		}
		if _, dup, err := s.Put(chunk(4)); dup || err != nil {
			t.Fatalf("Put again: dup=%v, %v", dup, err)
		}
		checkAll(t, s, 10)
		s.Close()

		s, rep = mustOpen(t, dir)
		if len(rep.Damaged) != 0 || rep.Checkpoint != "loaded" {
			t.Fatalf("second open: %+v", rep)
		}
		checkAll(t, s, 10)
		s.Close()
	}
}

// Losing the checkpoint must not turn one bad byte in an old segment into a
// store that can't be opened.
func TestRebuildSkipsDamageInOldSegments(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	putN(t, s, 0, 80)
	if n := s.Stats().Log.Syncs; n == 0 {
		t.Fatal("nothing written")
	}
	loc, _ := s.Lookup(Fingerprint(chunk(3)))
	if segs, _ := s.Segments(); len(segs) < 2 || loc.Segment != 1 {
		t.Fatalf("want chunk 3 in an old segment: %+v", loc)
	}
	s.Close()
	flipByte(t, dir, "seg-00000001.log", loc.Offset+RecordHeader)
	if err := os.Remove(filepath.Join(dir, ckptName)); err != nil {
		t.Fatal(err)
	}
	s, rep := mustOpen(t, dir)
	defer s.Close()
	if len(rep.Damaged) != 1 || !rep.Damaged[0].Has(loc) || rep.Entries != 79 {
		t.Fatalf("report %+v", rep)
	}
	if got, err := s.Get(Fingerprint(chunk(79))); err != nil || !bytes.Equal(got, chunk(79)) {
		t.Fatal(err)
	}
}

// GC keeps damaged bytes while a snapshot still misses the chunk, and removes
// them once a good copy exists.
func TestGCAfterHealing(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	putN(t, s, 0, 10)
	live := map[segment.Fingerprint]struct{}{}
	for i := range 10 {
		live[Fingerprint(chunk(i))] = struct{}{}
	}
	loc, _ := s.Lookup(Fingerprint(chunk(4)))
	s.Close()
	flipByte(t, dir, "seg-00000001.log", loc.Offset+RecordHeader)
	s, _ = mustOpen(t, dir)
	defer s.Close()
	before := logBytes(t, dir)
	if _, err := s.GC(bg, once(live), GCOptions{}); !errors.Is(err, segment.ErrCorrupt) {
		t.Fatalf("GC while the chunk is missing: %v", err)
	}
	if after := logBytes(t, dir); after < before {
		t.Fatal("deleted data")
	}
	if _, _, err := s.Put(chunk(4)); err != nil {
		t.Fatal(err)
	}
	rep, err := s.GC(bg, once(live), GCOptions{})
	if err != nil || rep.Compacted == 0 {
		t.Fatalf("GC after healing: %+v, %v", rep, err)
	}
	checkAll(t, s, 10)
}
