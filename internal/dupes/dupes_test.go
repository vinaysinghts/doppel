package dupes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
)

// realHash gives each worker its own hashing.Hasher, exactly like the CLI.
func realHash() HashFunc { return hashing.NewHasher().File }

// writeTree creates files under a temp dir. Keys are relative paths, values are contents.
func writeTree(t testing.TB, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestFind(t *testing.T) {
	tests := []struct {
		name       string
		files      map[string]string
		wantGroups [][]string // relative paths per group, in output order
		wantHashed int        // proves the size pre-filter skips unique sizes
	}{
		{
			name:       "no files",
			files:      map[string]string{},
			wantGroups: nil,
		},
		{
			name:       "all unique sizes are never hashed",
			files:      map[string]string{"a": "1", "b": "22", "c": "333"},
			wantGroups: nil,
			wantHashed: 0,
		},
		{
			name:       "same size, different content",
			files:      map[string]string{"a": "abc", "b": "xyz"},
			wantGroups: nil,
			wantHashed: 2,
		},
		{
			name:       "one duplicate pair",
			files:      map[string]string{"a": "hello", "b": "hello", "c": "other!"},
			wantGroups: [][]string{{"a", "b"}},
			wantHashed: 2,
		},
		{
			name: "nested dirs and a triple",
			files: map[string]string{
				"x/1.jpg": "photo", "y/2.jpg": "photo", "y/z/3.jpg": "photo",
				"doc.txt": "doc",
			},
			wantGroups: [][]string{{"x/1.jpg", "y/2.jpg", "y/z/3.jpg"}},
			wantHashed: 3,
		},
		{
			name: "larger waste sorts first",
			files: map[string]string{
				"s1": "ab", "s2": "ab",
				"b1": "bigger-file", "b2": "bigger-file",
			},
			wantGroups: [][]string{{"b1", "b2"}, {"s1", "s2"}},
			wantHashed: 4,
		},
	}

	// Same expectations with 1 worker (sequential) and 4 (parallel): the
	// output must not depend on how goroutines happen to be scheduled.
	for _, workers := range []int{1, 4} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s/workers=%d", tt.name, workers), func(t *testing.T) {
				root := writeTree(t, tt.files)
				sc, err := scan.Walk(root, scan.Options{MinSize: 1})
				if err != nil {
					t.Fatal(err)
				}
				res, err := Find(context.Background(), sc.Files, Options{Workers: workers, NewHash: realHash})
				if err != nil {
					t.Fatal(err)
				}
				if len(res.Groups) != len(tt.wantGroups) {
					t.Fatalf("got %d groups, want %d: %+v", len(res.Groups), len(tt.wantGroups), res.Groups)
				}
				for i, want := range tt.wantGroups {
					got := res.Groups[i].Paths
					if len(got) != len(want) {
						t.Fatalf("group %d: got %v, want %v", i, got, want)
					}
					for j := range want {
						if got[j] != filepath.Join(root, want[j]) {
							t.Errorf("group %d path %d: got %s, want %s", i, j, got[j], want[j])
						}
					}
				}
				if res.Stats.Hashed != tt.wantHashed {
					t.Errorf("hashed %d files, want %d", res.Stats.Hashed, tt.wantHashed)
				}
			})
		}
	}
}

func TestFindHashErrorIsNotFatal(t *testing.T) {
	files := []scan.File{{Path: "a", Size: 5}, {Path: "b", Size: 5}, {Path: "gone", Size: 5}}
	stub := func() HashFunc {
		return func(_ context.Context, f scan.File) (string, int64, error) {
			if f.Path == "gone" {
				return "", 0, os.ErrNotExist // file deleted between walk and hash
			}
			return "same", 5, nil
		}
	}
	res, err := Find(context.Background(), files, Options{Workers: 2, NewHash: stub})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Groups) != 1 || len(res.Groups[0].Paths) != 2 {
		t.Fatalf("want one group of 2, got %+v", res.Groups)
	}
	if len(res.Errors) != 1 || !errors.Is(res.Errors[0], os.ErrNotExist) {
		t.Fatalf("want 1 ErrNotExist, got %v", res.Errors)
	}
}

func TestFindSkipsChangedFiles(t *testing.T) {
	files := []scan.File{{Path: "a", Size: 5}, {Path: "b", Size: 5}, {Path: "edited", Size: 5}}
	stub := func() HashFunc {
		return func(_ context.Context, f scan.File) (string, int64, error) {
			if f.Path == "edited" {
				return "", 5, fmt.Errorf("while reading: %w", scan.ErrChanged)
			}
			return "same", 5, nil
		}
	}
	res, err := Find(context.Background(), files, Options{Workers: 2, NewHash: stub})
	if err != nil {
		t.Fatal(err)
	}
	// "edited" would hash to "same" if it were trusted; it must not join the group.
	if len(res.Groups) != 1 || len(res.Groups[0].Paths) != 2 {
		t.Fatalf("want one group of a, b; got %+v", res.Groups)
	}
	if res.Stats.Changed != 1 || len(res.Changed) != 1 || res.Changed[0] != "edited" {
		t.Fatalf("changed = %d %v, want 1 [edited]", res.Stats.Changed, res.Changed)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("a changed file is skipped, not an error; got %v", res.Errors)
	}
}

// TestFindRealFileChangedAfterWalk uses the real walk and hasher end to end.
func TestFindRealFileChangedAfterWalk(t *testing.T) {
	root := writeTree(t, map[string]string{"a": "hello", "b": "hello", "c": "hello"})
	sc, err := scan.Walk(root, scan.Options{MinSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Edit c after the walk recorded its state, keeping size and content
	// identical but bumping mtime: still a change the scan must not trust.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(root, "c"), later, later); err != nil {
		t.Fatal(err)
	}
	res, err := Find(context.Background(), sc.Files, Options{Workers: 2, NewHash: realHash})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Groups) != 1 || len(res.Groups[0].Paths) != 2 || res.Stats.Changed != 1 {
		t.Fatalf("groups = %+v, changed = %v; want group [a b] and c skipped", res.Groups, res.Changed)
	}
}

func TestFindOneHasherPerWorker(t *testing.T) {
	var made atomic.Int32
	newHash := func() HashFunc {
		made.Add(1)
		return func(context.Context, scan.File) (string, int64, error) { return "h", 1, nil }
	}
	files := make([]scan.File, 50)
	for i := range files {
		files[i] = scan.File{Path: fmt.Sprint(i), Size: 1}
	}
	if _, err := Find(context.Background(), files, Options{Workers: 3, NewHash: newHash}); err != nil {
		t.Fatal(err)
	}
	if got := made.Load(); got != 3 {
		t.Fatalf("NewHash called %d times, want 3 (one per worker, not per file)", got)
	}
}

// TestFindCancelStopsAndLeaksNothing cancels mid-run while workers are blocked
// inside the hash function, then checks that Find returns promptly and that
// every goroutine it started has exited.
func TestFindCancelStopsAndLeaksNothing(t *testing.T) {
	before := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 100)
	slow := func() HashFunc {
		return func(ctx context.Context, _ scan.File) (string, int64, error) {
			started <- struct{}{}
			<-ctx.Done() // behaves like a huge file: only cancellation ends it
			return "", 0, ctx.Err()
		}
	}
	files := make([]scan.File, 100)
	for i := range files {
		files[i] = scan.File{Path: fmt.Sprint(i), Size: 1}
	}

	done := make(chan struct{})
	var err error
	go func() {
		_, err = Find(ctx, files, Options{Workers: 4, NewHash: slow})
		close(done)
	}()
	<-started
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Find did not return within 2s of cancel")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	// Goroutines exit asynchronously; give the scheduler a moment.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Fatalf("goroutine leak: %d before, %d after", before, n)
	}
}

func TestWastedBytes(t *testing.T) {
	g := Group{Size: 100, Paths: []string{"a", "b", "c"}}
	if got := g.Wasted(); got != 200 {
		t.Errorf("Wasted() = %d, want 200", got)
	}
}

// BenchmarkFind compares worker counts on 1,000 files of 64 KiB; every 10th
// file is a copy of another. workers=1 is the week-1 baseline shape.
func BenchmarkFind(b *testing.B) {
	files := make(map[string]string, 1000)
	body := make([]byte, 64<<10)
	for i := 0; i < 1000; i++ {
		id := i
		if i%10 == 0 && i > 0 {
			id = i - 1 // duplicate of the previous file
		}
		copy(body, fmt.Sprintf("file-%08d", id))
		files[fmt.Sprintf("d%02d/f%04d", i%20, i)] = string(body)
	}
	root := writeTree(b, files)
	sc, err := scan.Walk(root, scan.Options{MinSize: 1})
	if err != nil {
		b.Fatal(err)
	}
	for _, workers := range []int{1, 2, 4, 8} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			b.SetBytes(int64(len(sc.Files)) * int64(len(body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				res, err := Find(context.Background(), sc.Files, Options{Workers: workers, NewHash: realHash})
				if err != nil || res.Stats.Groups != 99 {
					b.Fatalf("groups = %d, err = %v", res.Stats.Groups, err)
				}
			}
		})
	}
}
