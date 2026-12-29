// Package pool runs jobs on a fixed number of goroutines.
//
// It is the fan-out / fan-in shape from ADR 0004, written once with generics
// so every stage (whole-file hashing, chunking) reuses the same, tested
// concurrency code:
//
//	producer ──jobs──▶ N workers ──results──▶ collect (caller's goroutine)
//	                          closer: wg.Wait(); close(results)
package pool

import (
	"context"
	"runtime"
	"sync"
)

// Size resolves a requested worker count: <= 0 means one per CPU.
func Size(workers int) int {
	if workers <= 0 {
		return runtime.GOMAXPROCS(0) // not NumCPU: a container may be allowed fewer
	}
	return workers
}

// Run processes every job on Size(workers) goroutines.
//
//   - newWorker is called once per worker goroutine. Put per-worker state
//     (a reusable buffer, a hash) in its closure; it is never shared.
//   - collect is called for every result on the CALLER's goroutine, one at a
//     time, so it can update maps and counters without a mutex.
//
// If ctx is cancelled, no new jobs are handed out, in-flight jobs finish (they
// receive ctx and should return early), and Run returns ctx.Err() after every
// goroutine it started has exited.
func Run[J, R any](
	ctx context.Context,
	jobs []J,
	workers int,
	newWorker func() func(context.Context, J) R,
	collect func(R),
) error {
	n := Size(workers)
	in := make(chan J)
	out := make(chan R, n)

	// Producer: the only sender on in, so it closes in.
	go func() {
		defer close(in)
		for _, j := range jobs {
			select {
			case in <- j:
			case <-ctx.Done():
				return
			}
		}
	}()

	// Workers: N senders on out.
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			do := newWorker()
			for j := range in {
				out <- do(ctx, j)
			}
		}()
	}

	// Closer: out has N senders, so it may close only after all have exited.
	go func() {
		wg.Wait()
		close(out)
	}()

	// Collector: keeps reading until out is closed, so no worker blocks forever.
	for r := range out {
		collect(r)
	}
	return ctx.Err()
}
