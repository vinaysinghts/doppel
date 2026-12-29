package pool

import (
	"context"
	"errors"
	"runtime"
	"sort"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunProcessesEveryJobOnce(t *testing.T) {
	jobs := make([]int, 1000)
	for i := range jobs {
		jobs[i] = i
	}
	for _, workers := range []int{1, 3, 16} {
		var got []int
		var made atomic.Int32
		err := Run(context.Background(), jobs, workers,
			func() func(context.Context, int) int {
				made.Add(1)
				return func(_ context.Context, j int) int { return j * 2 }
			},
			func(r int) { got = append(got, r) }, // no mutex: collect runs on this goroutine
		)
		if err != nil {
			t.Fatal(err)
		}
		if int(made.Load()) != workers {
			t.Fatalf("workers=%d: newWorker called %d times", workers, made.Load())
		}
		sort.Ints(got)
		for i, r := range got {
			if r != i*2 {
				t.Fatalf("workers=%d: result %d = %d, want %d (lost or duplicated job)", workers, i, r, i*2)
			}
		}
		if len(got) != len(jobs) {
			t.Fatalf("workers=%d: %d results, want %d", workers, len(got), len(jobs))
		}
	}
}

func TestRunCancelReturnsAndLeaksNothing(t *testing.T) {
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 100)
	jobs := make([]int, 100)

	done := make(chan error)
	go func() {
		done <- Run(ctx, jobs, 4,
			func() func(context.Context, int) int {
				return func(ctx context.Context, _ int) int {
					started <- struct{}{}
					<-ctx.Done() // a job that only cancellation ends
					return 0
				}
			},
			func(int) {})
	}()
	<-started
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return within 2s of cancel")
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Fatalf("goroutine leak: %d before, %d after", before, n)
	}
}

func TestSize(t *testing.T) {
	if Size(0) != runtime.GOMAXPROCS(0) || Size(-1) != runtime.GOMAXPROCS(0) || Size(5) != 5 {
		t.Fatal("Size: <= 0 must mean GOMAXPROCS, otherwise the value given")
	}
}
