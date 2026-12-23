package shared

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/store"
)

func newSet(opens *atomic.Int32) *Stores {
	return New(func(dir string) (*store.Store, store.OpenReport, error) {
		opens.Add(1)
		return store.Open(dir, store.Options{})
	})
}

func borrow(t *testing.T, s *Stores, dir string, m Mode, linger time.Duration) *Handle {
	t.Helper()
	h, err := s.Borrow(context.Background(), dir, m, linger)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestOneOpenStoreForAll(t *testing.T) {
	var opens atomic.Int32
	s, dir := newSet(&opens), t.TempDir()
	a, b := borrow(t, s, dir, Together, 0), borrow(t, s, dir, Together, 0)
	if a.Store != b.Store || opens.Load() != 1 || a.Report == nil || b.Report != nil {
		t.Fatal("the store was not shared")
	}
	a.Release()
	a.Release() // twice is harmless
	if _, _, err := b.Store.Put([]byte("still open")); err != nil {
		t.Fatal(err)
	}
	if err := b.Release(); err != nil {
		t.Fatal(err)
	}
	direct, _, err := store.Open(dir, store.Options{}) // the last user released the lock
	if err != nil {
		t.Fatal(err)
	}
	direct.Close()
}

func TestLinger(t *testing.T) {
	var opens atomic.Int32
	s, dir := newSet(&opens), t.TempDir()
	for i := 0; i < 5; i++ {
		borrow(t, s, dir, Together, time.Minute).Release()
	}
	if opens.Load() != 1 {
		t.Fatalf("opened %d times", opens.Load())
	}
	s.Close()
	borrow(t, s, dir, Together, 10*time.Millisecond).Release()
	for i := 0; ; i++ {
		direct, _, err := store.Open(dir, store.Options{})
		if err == nil {
			direct.Close()
			return
		}
		if i == 200 {
			t.Fatal("an idle store was never closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLockIsFairAndCancelable(t *testing.T) {
	var l queueLock
	bg := context.Background()
	l.lock(bg, Together)
	var order []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := func(name string, m Mode) {
		wg.Add(1)
		n := func() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.queue) }
		before := n()
		go func() {
			defer wg.Done()
			l.lock(bg, m)
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			l.unlock(m)
		}()
		for n() == before {
			time.Sleep(time.Millisecond)
		}
	}
	start("verify", Alone)
	start("backup", Together) // could share with the holder, but must not pass verify

	ctx, cancel := context.WithTimeout(bg, 10*time.Millisecond)
	defer cancel()
	if err := l.lock(ctx, Alone); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("gave up with %v", err)
	}
	l.unlock(Together)
	wg.Wait()
	if len(order) != 2 || order[0] != "verify" {
		t.Fatalf("order %v", order)
	}
	if err := l.lock(bg, Alone); err != nil || l.held != [3]int{Alone: 1} {
		t.Fatal("lock left in a bad state")
	}
}

func TestWhoMayShare(t *testing.T) {
	for _, c := range []struct {
		held, want Mode
		ok         bool
	}{
		{Together, Together, true}, {Together, Collect, true}, {Collect, Together, true},
		{Collect, Collect, false}, {Together, Alone, false}, {Collect, Alone, false},
		{Alone, Together, false}, {Alone, Collect, false}, {Alone, Alone, false},
	} {
		var l queueLock
		l.take(c.held)
		if l.free(c.want) != c.ok {
			t.Errorf("mode %d beside %d: want %v", c.want, c.held, c.ok)
		}
	}
}

// Many users coming and going must never see a closed store.
func TestBorrowReleaseRace(t *testing.T) {
	var opens atomic.Int32
	s, dir := newSet(&opens), t.TempDir()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				mode := Together
				if g == 0 {
					mode = Mode(i % 3)
				}
				h, err := s.Borrow(context.Background(), dir, mode, time.Duration(i%3)*time.Millisecond)
				if err != nil {
					t.Error(err)
					return
				}
				if _, _, err := h.Store.Put([]byte{byte(g), byte(i)}); err != nil {
					t.Error(err)
				}
				h.Release()
			}
		}()
	}
	wg.Wait()
	s.Close()
}

func TestSlotsAreLimited(t *testing.T) {
	s := New(nil)
	ctx := With(context.Background(), s)
	var dones []func()
	for i := 0; i < cap(s.slots); i++ {
		d, err := Slot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		dones = append(dones, d)
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := Slot(short); err == nil {
		t.Fatal("one slot too many")
	}
	dones[0]()
	if _, err := Slot(ctx); err != nil {
		t.Fatal(err)
	}
	if d, err := Slot(context.Background()); err != nil {
		t.Fatal(err)
	} else {
		d() // no set: no limit
	}
}
