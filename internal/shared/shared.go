// Package shared lets everything in one process use the same open stores
// (ADR 0020).
//
// A store can be opened by one process at a time, and only once in it. The
// server runs several backups and API requests at the same time, so they
// borrow one open store instead of opening their own. Garbage collection runs
// beside them (ADR 0022); verify borrows the store alone.
package shared

import (
	"context"
	"runtime"
	"sync"
	"time"

	"github.com/vinaysinghts/doppel/internal/store"
)

// Stores is the set of stores this process has open, and the limit on how much
// it does at once. Safe for concurrent use.
type Stores struct {
	open func(dir string) (*store.Store, store.OpenReport, error)
	// slots limits files processed at once over all jobs. Each job brings one
	// worker per CPU; without this, three jobs would run three per CPU.
	// Waiting goroutines are served in order, so jobs get equal shares and a
	// small backup moves along beside a huge one.
	slots chan struct{}

	mu      sync.Mutex
	entries map[string]*entry
}

type entry struct {
	lock queueLock

	// Guarded by Stores.mu.
	users int
	until time.Time // keep open until then even without users
	timer *time.Timer

	openMu sync.Mutex // held while opening or closing; guards st
	st     *store.Store
}

// New returns an empty set that opens stores with open.
func New(open func(dir string) (*store.Store, store.OpenReport, error)) *Stores {
	return &Stores{open: open, slots: make(chan struct{}, runtime.GOMAXPROCS(0)), entries: map[string]*entry{}}
}

// Handle is a borrowed store. Release it exactly once.
type Handle struct {
	Store *store.Store
	// Report is set if this call opened the store, nil if it already was open.
	Report  *store.OpenReport
	release func() error
	once    sync.Once
}

// Release gives the store back. The last user closes it, which writes its
// checkpoint; the error is from that.
func (h *Handle) Release() error {
	var err error
	h.once.Do(func() { err = h.release() })
	return err
}

// Borrow waits for its turn and returns the store in dir, opening it if
// needed. linger keeps it open that long after the last user, for callers
// that come in quick succession: opening a big store takes a second and closing
// it writes the whole index.
func (s *Stores) Borrow(ctx context.Context, dir string, mode Mode, linger time.Duration) (*Handle, error) {
	e := s.enter(dir)

	if err := e.lock.lock(ctx, mode); err != nil {
		s.leave(e, 0)
		return nil, err
	}
	h := &Handle{}
	e.openMu.Lock()
	if e.st != nil && e.st.Failed() != nil {
		// A write failed. The store must be opened again before it takes more,
		// which can happen as soon as nobody else uses it.
		s.mu.Lock()
		alone := e.users == 1
		s.mu.Unlock()
		if alone {
			e.st.Close()
			e.st = nil
		}
	}
	if e.st == nil {
		st, rep, err := s.open(dir)
		if err != nil {
			e.openMu.Unlock()
			e.lock.unlock(mode)
			s.leave(e, 0)
			return nil, err
		}
		e.st, h.Report = st, &rep
	}
	h.Store = e.st
	e.openMu.Unlock()
	end := func() {}
	if mode == Together {
		end = h.Store.Begin() // GC waits for us if we were here first
	}
	h.release = func() error {
		end()
		e.lock.unlock(mode)
		return s.leave(e, linger)
	}
	return h, nil
}

func (s *Stores) enter(dir string) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[dir]
	if e == nil {
		e = &entry{}
		s.entries[dir] = e
	}
	e.users++ // from here on nobody closes it under us
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	return e
}

// WhileClosed waits until nobody uses the store in dir, closes it if it was
// still open, and runs fn. Nobody can open it here before fn returns.
func (s *Stores) WhileClosed(ctx context.Context, dir string, fn func() error) error {
	e := s.enter(dir)
	if err := e.lock.lock(ctx, Alone); err != nil {
		s.leave(e, 0)
		return err
	}
	e.openMu.Lock()
	var err error
	if e.st != nil {
		err = e.st.Close()
		e.st = nil
	}
	if err == nil {
		err = fn()
	}
	e.openMu.Unlock()
	e.lock.unlock(Alone)
	s.leave(e, 0)
	return err
}

// leave drops one user and closes the store if it was the last.
func (s *Stores) leave(e *entry, linger time.Duration) error {
	s.mu.Lock()
	e.users--
	if t := time.Now().Add(linger); linger > 0 && t.After(e.until) {
		e.until = t
	}
	if e.users > 0 {
		s.mu.Unlock()
		return nil
	}
	if wait := time.Until(e.until); wait > 0 {
		if e.timer != nil {
			e.timer.Stop()
		}
		e.timer = time.AfterFunc(wait, func() { s.closeIdle(e) })
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	return s.closeIdle(e)
}

func (s *Stores) closeIdle(e *entry) error {
	e.openMu.Lock() // a Borrow that arrives now waits here, then opens it again
	defer e.openMu.Unlock()
	s.mu.Lock()
	busy := e.users > 0
	s.mu.Unlock()
	if busy || e.st == nil {
		return nil
	}
	err := e.st.Close()
	e.st = nil
	return err
}

// Close closes every store still open. Call it when nothing uses them.
func (s *Stores) Close() {
	s.mu.Lock()
	var all []*entry
	for _, e := range s.entries {
		if e.timer != nil {
			e.timer.Stop()
		}
		e.until = time.Time{}
		all = append(all, e)
	}
	s.mu.Unlock()
	for _, e := range all { // lock order: openMu before mu, as in closeIdle
		e.openMu.Lock()
		if e.st != nil {
			e.st.Close()
			e.st = nil
		}
		e.openMu.Unlock()
	}
}

type ctxKey struct{}

// With makes s available to commands run with the returned context.
func With(ctx context.Context, s *Stores) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

// From returns the set in ctx, or nil: then a command opens its own store.
func From(ctx context.Context) *Stores {
	s, _ := ctx.Value(ctxKey{}).(*Stores)
	return s
}

// Slot waits for permission to process one file and returns the function that
// gives it back. Without a set in ctx it returns at once.
func Slot(ctx context.Context) (done func(), err error) {
	s := From(ctx)
	if s == nil {
		return func() {}, nil
	}
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
