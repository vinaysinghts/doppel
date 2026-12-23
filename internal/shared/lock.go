package shared

import (
	"context"
	"slices"
	"sync"
)

// queueLock is a read/write lock that serves callers in arrival order.
//
// sync.RWMutex would nearly do, but a caller can't give up waiting, and the
// order matters here: once a garbage collection waits, later backups queue
// behind it, so a steady stream of backups can't keep it out forever.
type queueLock struct {
	mu      sync.Mutex
	readers int
	writer  bool
	queue   []*waiter
}

type waiter struct {
	excl  bool
	ready chan struct{} // closed when granted
}

func (l *queueLock) lock(ctx context.Context, excl bool) error {
	l.mu.Lock()
	if len(l.queue) == 0 && l.free(excl) {
		l.take(excl)
		l.mu.Unlock()
		return nil
	}
	w := &waiter{excl: excl, ready: make(chan struct{})}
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
		l.drop(excl)
	}
	return ctx.Err()
}

func (l *queueLock) unlock(excl bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.drop(excl)
}

// The rest is called with mu held.

func (l *queueLock) free(excl bool) bool { return !l.writer && (!excl || l.readers == 0) }

func (l *queueLock) take(excl bool) {
	if excl {
		l.writer = true
	} else {
		l.readers++
	}
}

func (l *queueLock) drop(excl bool) {
	if excl {
		l.writer = false
	} else {
		l.readers--
	}
	l.grant()
}

func (l *queueLock) grant() {
	for len(l.queue) > 0 && l.free(l.queue[0].excl) {
		w := l.queue[0]
		l.queue = l.queue[1:]
		l.take(w.excl)
		close(w.ready)
	}
}
