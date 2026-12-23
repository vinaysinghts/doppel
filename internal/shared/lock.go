package shared

import (
	"context"
	"slices"
	"sync"
)

// Mode says who may use a store at the same time.
type Mode int

const (
	// Together: backups, restores, API requests, any number of them.
	Together Mode = iota
	// Collect: garbage collection. Runs beside Together users, one at a time.
	Collect
	// Alone: verify. It would take a half-finished backup for damage.
	Alone
)

// queueLock is a lock with these modes that serves callers in arrival order.
//
// sync.RWMutex would nearly do, but a caller can't give up waiting, and the
// order matters here: once a verify waits, later backups queue behind it, so a
// steady stream of backups can't keep it out forever.
type queueLock struct {
	mu    sync.Mutex
	held  [3]int // holders per Mode
	queue []*waiter
}

type waiter struct {
	mode  Mode
	ready chan struct{} // closed when granted
}

func (l *queueLock) lock(ctx context.Context, mode Mode) error {
	l.mu.Lock()
	if len(l.queue) == 0 && l.free(mode) {
		l.take(mode)
		l.mu.Unlock()
		return nil
	}
	w := &waiter{mode: mode, ready: make(chan struct{})}
	l.queue = append(l.queue, w)
	l.mu.Unlock()
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := slices.Index(l.queue, w); i >= 0 {
		l.queue = slices.Delete(l.queue, i, i+1)
		l.grant() // we may have been what the others were waiting for
	} else { // granted at the same moment: give it back
		l.drop(mode)
	}
	return ctx.Err()
}

func (l *queueLock) unlock(mode Mode) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.drop(mode)
}

// The rest is called with mu held.

func (l *queueLock) free(mode Mode) bool {
	switch mode {
	case Together:
		return l.held[Alone] == 0
	case Collect:
		return l.held[Alone] == 0 && l.held[Collect] == 0
	}
	return l.held == [3]int{}
}

func (l *queueLock) take(mode Mode) { l.held[mode]++ }

func (l *queueLock) drop(mode Mode) {
	l.held[mode]--
	l.grant()
}

func (l *queueLock) grant() {
	for len(l.queue) > 0 && l.free(l.queue[0].mode) {
		w := l.queue[0]
		l.queue = l.queue[1:]
		l.take(w.mode)
		close(w.ready)
	}
}
