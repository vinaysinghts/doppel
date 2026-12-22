package store

import (
	"testing"
	"time"
)

// A writes X and needs Y; B writes Y and needs X. If each waited for the other
// this would hang. Nobody waits, so both commit and each chunk is written once.
func TestCrossedBatchesDoNotDeadlock(t *testing.T) {
	s, _ := mustOpen(t, t.TempDir())
	defer s.Close()
	x, y := []byte("chunk X"), []byte("chunk Y")
	a, b := s.NewBatch(), s.NewBatch()
	a.Add(x)
	b.Add(y)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Add(y)
		b.Add(x)
		a.Commit()
		b.Commit()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: two batches waiting for each other")
	}
	st := s.Stats()
	if st.Log.Appends != 2 || st.Orphans != 0 || st.Shared != 2 || a.Shared != 1 || b.Shared != 1 {
		t.Fatalf("stats %+v", st)
	}
	if len(s.inflight) != 0 {
		t.Fatalf("%d entries left in flight", len(s.inflight))
	}
}

// A batch that only shares someone else's record must still fsync before it
// reports success: the owner may never commit.
func TestSharerMakesTheRecordDurableItself(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	owner, sharer := s.NewBatch(), s.NewBatch()
	fp, _, _ := owner.Add([]byte("shared"))
	if _, dup, _ := sharer.Add([]byte("shared")); !dup {
		t.Fatal("sharer wrote a second copy")
	}
	if _, ok := s.Lookup(fp); ok {
		t.Fatal("indexed before anyone fsynced")
	}
	before := s.Stats().Log.Syncs
	if err := sharer.Commit(); err != nil {
		t.Fatal(err)
	}
	if s.Stats().Log.Syncs != before+1 {
		t.Fatal("sharer reported success without an fsync")
	}
	if _, ok := s.Lookup(fp); !ok {
		t.Fatal("not indexed after the sharer committed")
	}
	s.crash() // the owner never commits
	s, _ = mustOpen(t, dir)
	defer s.Close()
	if got, err := s.Get(fp); err != nil || string(got) != "shared" {
		t.Fatalf("Get after crash = %q, %v", got, err)
	}
}
