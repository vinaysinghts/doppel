package dupes

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
)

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

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, tt.files)
			sc, err := scan.Walk(root, scan.Options{MinSize: 1})
			if err != nil {
				t.Fatal(err)
			}
			res := Find(sc.Files, hashing.File)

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

func TestFindHashErrorIsNotFatal(t *testing.T) {
	files := []scan.File{{Path: "a", Size: 5}, {Path: "b", Size: 5}, {Path: "gone", Size: 5}}
	hash := func(p string) (string, int64, error) {
		if p == "gone" {
			return "", 0, os.ErrNotExist // file deleted between walk and hash
		}
		return "same", 5, nil
	}
	res := Find(files, hash)
	if len(res.Groups) != 1 || len(res.Groups[0].Paths) != 2 {
		t.Fatalf("want one group of 2, got %+v", res.Groups)
	}
	if len(res.Errors) != 1 {
		t.Fatalf("want 1 error, got %v", res.Errors)
	}
}

func TestWastedBytes(t *testing.T) {
	g := Group{Size: 100, Paths: []string{"a", "b", "c"}}
	if got := g.Wasted(); got != 200 {
		t.Errorf("Wasted() = %d, want 200", got)
	}
}

// BenchmarkFind is the week-1 single-threaded baseline. Week 2 must beat it.
// 1,000 files of 64 KiB; every 10th file is a copy of another.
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
	b.SetBytes(int64(len(sc.Files)) * int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := Find(sc.Files, hashing.File)
		if res.Stats.Groups != 99 {
			b.Fatalf("groups = %d, want 99", res.Stats.Groups)
		}
	}
}
