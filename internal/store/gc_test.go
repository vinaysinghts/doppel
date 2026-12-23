package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/segment"
)

// gcStore holds 200 chunks across many small segments; live is the even ones.
func gcStore(t *testing.T) (string, *Store, map[segment.Fingerprint]struct{}) {
	t.Helper()
	dir := t.TempDir()
	s, _ := mustOpen(t, dir) // 16 KiB segments
	putN(t, s, 0, 200)
	live := map[segment.Fingerprint]struct{}{}
	for i := 0; i < 200; i += 2 {
		live[Fingerprint(chunk(i))] = struct{}{}
	}
	return dir, s, live
}

var bg = context.Background()

// once is a Marker for a store whose snapshots don't change during the GC.
func once(live map[segment.Fingerprint]struct{}) Marker {
	return func() (map[segment.Fingerprint]struct{}, error) {
		out := live
		live = nil
		return out, nil
	}
}

func checkLive(t *testing.T, s *Store) {
	t.Helper()
	for i := 0; i < 200; i += 2 {
		got, err := s.Get(Fingerprint(chunk(i)))
		if err != nil || string(got) != string(chunk(i)) {
			t.Fatalf("live chunk %d lost: %v", i, err)
		}
	}
}

func logBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	segs, _ := filepath.Glob(filepath.Join(dir, logDir, "seg-*.log"))
	for _, p := range segs {
		st, _ := os.Stat(p)
		n += st.Size()
	}
	return n
}

func TestGCRemovesUnreferencedKeepsLive(t *testing.T) {
	dir, s, live := gcStore(t)
	before := logBytes(t, dir)
	rep, err := s.GC(bg, once(live), GCOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", rep)
	if rep.Compacted == 0 || rep.FreedBytes == 0 || rep.IndexDropped != 100 || rep.MissingChunks != 0 {
		t.Fatalf("report %+v", rep)
	}
	checkLive(t, s)
	for i := 1; i < 200; i += 2 {
		if _, ok := s.Lookup(Fingerprint(chunk(i))); ok {
			t.Fatalf("unreferenced chunk %d still indexed", i)
		}
	}
	s.Close()
	if after := logBytes(t, dir); after >= before {
		t.Fatalf("log %d bytes before, %d after: nothing freed", before, after)
	}
	// From the checkpoint, then from a full replay.
	s, _ = mustOpen(t, dir)
	checkLive(t, s)
	s.Close()
	os.Remove(filepath.Join(dir, ckptName))
	s, rep2 := mustOpen(t, dir)
	defer s.Close()
	checkLive(t, s)
	t.Logf("full replay after GC: %d records", rep2.Replayed)
}

func TestGCDryRunChangesNothing(t *testing.T) {
	dir, s, live := gcStore(t)
	defer s.Close()
	before := logBytes(t, dir)
	rep, err := s.GC(bg, once(live), GCOptions{DryRun: true})
	if err != nil || rep.GarbageBytes == 0 || rep.FreedBytes == 0 {
		t.Fatalf("dry run %+v, %v", rep, err)
	}
	if logBytes(t, dir) != before || s.Stats().Entries != 200 {
		t.Fatal("dry run changed the store")
	}
}

func TestGCRespectsMinGarbage(t *testing.T) {
	_, s, _ := gcStore(t)
	defer s.Close()
	all := map[segment.Fingerprint]struct{}{}
	for i := 1; i < 200; i++ { // only chunk 0 is garbage
		all[Fingerprint(chunk(i))] = struct{}{}
	}
	rep, err := s.GC(bg, once(all), GCOptions{MinGarbage: 0.5})
	if err != nil || rep.Compacted != 0 || rep.CopiedBytes != 0 {
		t.Fatalf("a segment that's mostly live was compacted: %+v, %v", rep, err)
	}
}

// An orphan (a second copy that lost the race to the index) is garbage even
// though its fingerprint is live.
func TestGCCollectsOrphans(t *testing.T) {
	_, s, _ := gcStore(t)
	defer s.Close()
	s.Put([]byte("raced"))
	// Stores written before ADR 0015 (and crashed GCs) hold second copies.
	if _, err := s.log.Append(Fingerprint([]byte("raced")), []byte("raced")); err != nil {
		t.Fatal(err)
	}
	s.log.Sync()
	// seal the segment holding them by filling a new one
	putN(t, s, 1000, 1100)
	live := map[segment.Fingerprint]struct{}{Fingerprint([]byte("raced")): {}}
	if _, err := s.GC(bg, once(live), GCOptions{}); err != nil {
		t.Fatal(err)
	}
	copies := 0
	s.Scan(func(_ segment.Location, fp segment.Fingerprint) error {
		if fp == Fingerprint([]byte("raced")) {
			copies++
		}
		return nil
	})
	if got, err := s.Get(Fingerprint([]byte("raced"))); err != nil || string(got) != "raced" {
		t.Fatalf("live chunk lost: %v", err)
	}
	if copies > 1 {
		t.Fatalf("%d copies of the chunk remain; the orphan wasn't collected", copies)
	}
}

// Crash after every GC step: reopening must find every live chunk, and a
// second GC must finish the job.
func TestGCCrashAtEveryStep(t *testing.T) {
	for _, step := range []string{"flagged", "waited", "claimed", "copied", "repointed", "checkpointed"} {
		t.Run(step, func(t *testing.T) {
			dir, s, live := gcStore(t)
			boom := errors.New("crash at " + step)
			gcHook = func(at string) error {
				if at == step {
					return boom
				}
				return nil
			}
			_, err := s.GC(bg, once(live), GCOptions{})
			gcHook = nil
			if !errors.Is(err, boom) {
				t.Fatalf("GC = %v, want the injected crash", err)
			}
			s.crash()

			s, rep := mustOpen(t, dir)
			checkLive(t, s)
			t.Logf("reopened: checkpoint %s, replayed %d", rep.Checkpoint, rep.Replayed)
			if _, err := s.GC(bg, once(live), GCOptions{}); err != nil {
				t.Fatal(err)
			}
			checkLive(t, s)
			s.Close()
			s, _ = mustOpen(t, dir)
			defer s.Close()
			checkLive(t, s)
		})
	}
}

// A GC with nothing worth compacting must not write: no sealed segment, no
// checkpoint. A GC that does work writes exactly one checkpoint, not a second
// one on Close.
func TestGCWritesOnlyWhenNeeded(t *testing.T) {
	dir, s, live := gcStore(t)
	ckpt := filepath.Join(dir, ckptName)
	if _, err := s.GC(bg, once(live), GCOptions{}); err != nil {
		t.Fatal(err)
	}
	afterGC, err := os.Stat(ckpt)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	s.Close()
	afterClose, _ := os.Stat(ckpt)
	if !afterClose.ModTime().Equal(afterGC.ModTime()) {
		t.Fatal("Close rewrote the checkpoint GC had just written")
	}

	s, _ = mustOpen(t, dir)
	before, _ := s.log.Segments()
	rep, err := s.GC(bg, once(live), GCOptions{MinGarbage: 0.2})
	if err != nil || rep.Compacted != 0 {
		t.Fatalf("second GC: %+v, %v", rep, err)
	}
	after, _ := s.log.Segments()
	s.Close()
	st, _ := os.Stat(ckpt)
	if len(after) != len(before) || !st.ModTime().Equal(afterGC.ModTime()) {
		t.Fatalf("a GC with nothing to do wrote to the store: %d segments, was %d", len(after), len(before))
	}
	s, _ = mustOpen(t, dir)
	defer s.Close()
	checkLive(t, s)
}

func flipByte(t *testing.T, dir, seg string, at int64) {
	t.Helper()
	p := filepath.Join(dir, logDir, seg)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	b[at] ^= 1
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
