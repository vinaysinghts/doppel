package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/segment"
)

func at(t *testing.T, step string, fn func()) {
	t.Helper()
	gcHook = func(s string) error {
		if s == step {
			fn()
		}
		return nil
	}
	t.Cleanup(func() { gcHook = nil })
}

func set(fps ...segment.Fingerprint) map[segment.Fingerprint]struct{} {
	m := map[segment.Fingerprint]struct{}{}
	for _, f := range fps {
		m[f] = struct{}{}
	}
	return m
}

// The case that loses data in a simple design:
//
//  1. a running backup finds chunk X in the store and plans to use it
//  2. GC sees that no snapshot uses X, and flags it
//  3. GC deletes X
//  4. the backup saves its snapshot, which needs X
//
// The backup looked before the flag was set, so it could not rescue X. The
// test runs it twice: without waiting for running backups, to prove that the
// danger is real, and as GC works.
func TestBackupThatLookedBeforeTheFlag(t *testing.T) {
	for _, wait := range []bool{false, true} {
		_, s, live := gcStore(t)
		x := Fingerprint(chunk(1)) // no snapshot uses the odd ones
		end := s.Begin()
		if _, ok := s.Use(x); !ok { // 1
			t.Fatal("chunk not there to begin with")
		}
		var saved map[segment.Fingerprint]struct{}
		calls := 0
		mark := func() (map[segment.Fingerprint]struct{}, error) {
			if calls++; calls == 1 {
				return live, nil
			}
			return saved, nil
		}
		gcNoWait = !wait
		done := make(chan error, 1)
		go func() { // 2, 3
			_, err := s.GC(bg, mark, GCOptions{})
			done <- err
		}()
		if wait {
			select {
			case err := <-done:
				t.Fatalf("GC finished beside a backup it has to wait for: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			saved = set(x) // 4
			end()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		} else {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			end()
		}
		gcNoWait = false
		_, err := s.Get(x)
		if wait && err != nil {
			t.Fatalf("data loss: %v", err)
		}
		if !wait && !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected the chunk to be lost without the wait, got %v; does this test still test anything?", err)
		}
		checkLive(t, s)
		s.Close()
	}
}

// A backup that starts after the flags are set rescues what it needs, and GC
// doesn't wait for it.
func TestLateBackupRescues(t *testing.T) {
	_, s, live := gcStore(t)
	defer s.Close()
	x := Fingerprint(chunk(1))
	end := func() {}
	at(t, "waited", func() {
		end = s.Begin() // still open while GC finishes
		if _, dup, err := s.Put(chunk(1)); err != nil || !dup {
			t.Errorf("stored again (%v), %v: a prunable chunk should be reused", !dup, err)
		}
	})
	rep, err := s.GC(bg, once(live), GCOptions{})
	end()
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rescued != 1 || rep.IndexDropped != 99 {
		t.Errorf("rescued %d, dropped %d", rep.Rescued, rep.IndexDropped)
	}
	if got, err := s.Get(x); err != nil || string(got) != string(chunk(1)) {
		t.Fatalf("rescued chunk lost: %v", err)
	}
	checkLive(t, s)
}

// Once GC has claimed a chunk, a backup stores a new copy, and GC must delete
// the old one only. This has to survive a crash at any later step.
func TestClaimedChunkIsStoredAgain(t *testing.T) {
	for _, crash := range []string{"", "copied", "repointed", "checkpointed"} {
		t.Run("crash at "+crash, func(t *testing.T) {
			dir, s, live := gcStore(t)
			boom := errors.New("crash")
			gcHook = func(step string) error {
				if step == "claimed" {
					if _, dup, err := s.Put(chunk(1)); err != nil || dup {
						t.Errorf("dup %v, %v: a claimed chunk must not be reused", dup, err)
					}
				}
				if step == crash {
					return boom
				}
				return nil
			}
			_, err := s.GC(bg, once(live), GCOptions{})
			gcHook = nil
			if crash != "" {
				if !errors.Is(err, boom) {
					t.Fatal(err)
				}
				s.crash()
			} else if err != nil {
				t.Fatal(err)
			} else {
				s.Close()
			}
			s, _ = mustOpen(t, dir)
			defer s.Close()
			if got, err := s.Get(Fingerprint(chunk(1))); err != nil || string(got) != string(chunk(1)) {
				t.Fatalf("the new copy is lost: %v", err)
			}
			checkLive(t, s)
		})
	}
}

// Records of an unfinished batch are in the log but not in the index, so they
// look like garbage. GC must not take them, and a checkpoint must not claim to
// cover them.
func TestUnfinishedBatchSurvivesGCAndCrash(t *testing.T) {
	dir, s, live := gcStore(t)
	end := s.Begin()
	b := s.NewBatch()
	if _, _, err := b.Add([]byte("in flight")); err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint([]byte("in flight"))
	calls := 0
	done := make(chan error, 1)
	go func() {
		_, err := s.GC(bg, func() (map[segment.Fingerprint]struct{}, error) {
			if calls++; calls == 1 {
				return live, nil
			}
			return set(fp), nil
		}, GCOptions{})
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	if _, err := s.Checkpoint(); err != nil { // must neither block nor skip the record
		t.Fatal(err)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	end()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.crash()
	s, _ = mustOpen(t, dir)
	defer s.Close()
	if _, err := s.Get(fp); err != nil {
		t.Fatalf("a committed chunk is lost: %v", err)
	}
	checkLive(t, s)
}

func TestCheckpointWithAnOpenBatch(t *testing.T) {
	dir := t.TempDir()
	s, _ := mustOpen(t, dir)
	putN(t, s, 0, 5)
	b := s.NewBatch()
	b.Add([]byte("late"))
	if _, err := s.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	s.crash()
	s, rep := mustOpen(t, dir)
	defer s.Close()
	if _, err := s.Get(Fingerprint([]byte("late"))); err != nil || rep.Checkpoint != "loaded" {
		t.Fatalf("%v, checkpoint %s", err, rep.Checkpoint)
	}
}

func TestGCStopsAndRefusesASecond(t *testing.T) {
	dir, s, live := gcStore(t)
	defer s.Close()
	before := logBytes(t, dir)
	end := s.Begin()
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { _, err := s.GC(ctx, once(live), GCOptions{}); done <- err }()
	time.Sleep(30 * time.Millisecond) // it waits for the session
	if _, err := s.GC(bg, once(live), GCOptions{}); !errors.Is(err, ErrGCRunning) {
		t.Errorf("a second GC: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	end()
	if logBytes(t, dir) != before || s.Stats().Entries != 200 {
		t.Error("a canceled GC deleted something")
	}
	if _, ok := s.Lookup(Fingerprint(chunk(1))); !ok {
		t.Error("a canceled GC left chunks flagged")
	}
}

// If a record in a segment is damaged, GC must not delete the segment.
func TestGCStopsAtDamage(t *testing.T) {
	dir, s, live := gcStore(t)
	s.Close()
	flipByte(t, dir, "seg-00000003.log", 500)
	s, _ = mustOpen(t, dir)
	defer s.Close()
	before := logBytes(t, dir)
	if _, err := s.GC(bg, once(live), GCOptions{}); !errors.Is(err, segment.ErrCorrupt) {
		t.Fatalf("GC over a damaged segment: %v", err)
	}
	if after := logBytes(t, dir); after < before {
		t.Fatalf("deleted %d bytes", before-after)
	}
}
