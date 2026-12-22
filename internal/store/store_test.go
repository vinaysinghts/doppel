package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/index"
	"github.com/vinaysinghts/doppel/internal/segment"
)

func chunk(i int) []byte { return []byte(strings.Repeat(fmt.Sprintf("chunk-%d;", i), 50)) }

func mustOpen(t *testing.T, dir string) (*Store, OpenReport) {
	t.Helper()
	s, rep, err := Open(dir, Options{MaxSegmentBytes: 16 << 10})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, rep
}

func putN(t *testing.T, s *Store, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		if _, _, err := s.Put(chunk(i)); err != nil {
			t.Fatal(err)
		}
	}
}

func checkAll(t *testing.T, s *Store, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		got, err := s.Get(Fingerprint(chunk(i)))
		if err != nil || !bytes.Equal(got, chunk(i)) {
			t.Fatalf("chunk %d: %v", i, err)
		}
	}
}

func TestPutDedupesAndGet(t *testing.T) {
	s, _ := mustOpen(t, t.TempDir())
	defer s.Close()
	fp1, dup, err := s.Put([]byte("hello"))
	if err != nil || dup {
		t.Fatalf("first Put: dup=%v err=%v", dup, err)
	}
	fp2, dup, err := s.Put([]byte("hello"))
	if err != nil || !dup || fp2 != fp1 {
		t.Fatalf("second Put of the same bytes: dup=%v err=%v", dup, err)
	}
	if st := s.Stats(); st.Log.Appends != 1 || st.Entries != 1 {
		t.Fatalf("stats %+v: the duplicate was written", st)
	}
	if got, err := s.Get(fp1); err != nil || string(got) != "hello" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if _, err := s.Get(Fingerprint([]byte("absent"))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get of absent chunk = %v, want ErrNotFound", err)
	}
}

func TestBatchDedupesWithinItself(t *testing.T) {
	s, _ := mustOpen(t, t.TempDir())
	defer s.Close()
	b := s.NewBatch()
	for _, d := range []string{"a", "b", "a", "c", "b"} {
		if _, _, err := b.Add([]byte(d)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	if b.New != 3 || b.Dups != 2 || s.Stats().Log.Appends != 3 {
		t.Fatalf("new=%d dups=%d appends=%d, want 3/2/3", b.New, b.Dups, s.Stats().Log.Appends)
	}
}

// Data before pointer: until Commit, a chunk isn't in the index, so no one
// can be handed a fingerprint whose data might not survive a crash.
func TestNotVisibleBeforeCommit(t *testing.T) {
	s, _ := mustOpen(t, t.TempDir())
	defer s.Close()
	b := s.NewBatch()
	fp, _, _ := b.Add([]byte("pending"))
	if _, ok := s.Lookup(fp); ok {
		t.Fatal("chunk indexed before its batch was durable")
	}
	b.Commit()
	if _, ok := s.Lookup(fp); !ok {
		t.Fatal("chunk not indexed after Commit")
	}
}

func TestReopenWithoutCheckpointRebuildsFromLog(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	putN(t, s, 0, 200)
	s.crash() // no checkpoint: as if the process died
	os.Remove(filepath.Join(dir, ckptName))

	s, rep := mustOpen(t, dir)
	defer s.Close()
	if rep.Checkpoint != "none" || rep.Replayed != 200 || rep.Entries != 200 {
		t.Fatalf("report %+v, want a full replay of 200", rep)
	}
	checkAll(t, s, 200)
}

// The point of a checkpoint: reopening replays only what came after it.
func TestCheckpointThenReplayOnlyTheTail(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	putN(t, s, 0, 300)
	if _, err := s.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	putN(t, s, 300, 320)
	s.crash() // crash after the checkpoint: 20 records only in the log

	s, rep := mustOpen(t, dir)
	defer s.Close()
	if rep.Checkpoint != "loaded" || rep.FromCkpt != 300 || rep.Replayed != 20 || rep.Entries != 320 {
		t.Fatalf("report %+v, want 300 from checkpoint + 20 replayed", rep)
	}
	checkAll(t, s, 320)
}

func TestDamagedCheckpointFallsBackToFullRebuild(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	putN(t, s, 0, 50)
	s.Close()
	path := filepath.Join(dir, ckptName)
	b, _ := os.ReadFile(path)
	b[len(b)/2] ^= 0xff
	os.WriteFile(path, b, 0o644)

	s, rep := mustOpen(t, dir)
	defer s.Close()
	if !strings.HasPrefix(rep.Checkpoint, "ignored") || rep.Replayed != 50 || rep.Entries != 50 {
		t.Fatalf("report %+v, want the checkpoint ignored and a full replay", rep)
	}
	checkAll(t, s, 50)
}

// A checkpoint that claims more log than exists (the log lost its tail) must
// not be trusted.
func TestCheckpointAheadOfLogIsIgnored(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	putN(t, s, 0, 10)
	s.Close()
	segs, _ := filepath.Glob(filepath.Join(dir, logDir, "seg-*.log"))
	last := segs[len(segs)-1]
	st, _ := os.Stat(last)
	os.Truncate(last, 0)
	if st.Size() == 0 {
		t.Skip("last segment was already empty")
	}

	s, rep := mustOpen(t, dir)
	defer s.Close()
	if !strings.HasPrefix(rep.Checkpoint, "ignored") {
		t.Fatalf("report %+v, want the checkpoint ignored", rep)
	}
	if rep.Entries >= 10 {
		t.Fatalf("index has %d entries for a log that lost records", rep.Entries)
	}
}

// Many writers storing overlapping data: every chunk retrievable, each
// distinct chunk indexed once, extra copies counted as orphans.
func TestConcurrentBatches(t *testing.T) {
	s, _ := mustOpen(t, t.TempDir())
	defer s.Close()
	const writers, distinct = 16, 100
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			b := s.NewBatch()
			for i := 0; i < distinct; i++ {
				if _, _, err := b.Add(chunk((i + w*7) % distinct)); err != nil {
					t.Error(err)
				}
			}
			if err := b.Commit(); err != nil {
				t.Error(err)
			}
		}(w)
	}
	// A checkpoint racing with the batches must still cover everything.
	wg.Add(1)
	go func() { defer wg.Done(); s.Checkpoint() }()
	wg.Wait()
	st := s.Stats()
	if st.Entries != distinct {
		t.Fatalf("%d index entries, want %d", st.Entries, distinct)
	}
	if st.Orphans != 0 || st.Log.Appends != int64(distinct) {
		t.Fatalf("appends %d != distinct %d + orphans %d", st.Log.Appends, distinct, st.Orphans)
	}
	t.Logf("%d writers x %d chunks: %d appends, %d orphans", writers, distinct, st.Log.Appends, st.Orphans)
	checkAll(t, s, distinct)
}

// Get verifies the data against the fingerprint, not just the record CRC.
func TestGetDetectsWrongData(t *testing.T) {
	s, _ := mustOpen(t, t.TempDir())
	defer s.Close()
	fp, _, _ := s.Put([]byte("real data"))
	other, _, _ := s.Put([]byte("other data"))
	loc, _ := s.Lookup(other)
	s.idx = indexWith(fp, loc) // index points fp at the wrong record
	if _, err := s.Get(fp); !errors.Is(err, segment.ErrCorrupt) {
		t.Fatalf("Get through a wrong pointer = %v, want ErrCorrupt", err)
	}
}

func indexWith(fp segment.Fingerprint, loc segment.Location) *index.Index {
	ix := index.New(1)
	ix.Add(fp, loc)
	return ix
}

// A session that changes nothing must not rewrite the checkpoint.
func TestReadOnlySessionWritesNoCheckpoint(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	putN(t, s, 0, 10)
	s.Close()
	path := filepath.Join(dir, ckptName)
	before, _ := os.Stat(path)
	time.Sleep(20 * time.Millisecond)

	s, _ = mustOpen(t, dir)
	checkAll(t, s, 10) // reads only
	s.Close()
	after, _ := os.Stat(path)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("read-only session rewrote the checkpoint")
	}

	s, _ = mustOpen(t, dir)
	putN(t, s, 10, 11)
	s.Close()
	if c, _ := os.Stat(path); c.ModTime().Equal(before.ModTime()) {
		t.Fatal("checkpoint not rewritten after a write")
	}
}

// crash stops the store without a checkpoint, as kill -9 would: the log is
// closed and the lock released (the kernel does that when a process dies).
func (s *Store) crash() {
	s.log.Close()
	s.lock.Close()
}

func TestSecondOpenIsRefused(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	if _, _, err := Open(dir, Options{}); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Open = %v, want ErrLocked", err)
	}
	s.Close()
	s2, _ := mustOpen(t, dir) // released on Close
	s2.Close()
}
