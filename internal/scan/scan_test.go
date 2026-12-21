package scan

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWalk(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "a.txt"), "hello")
	mustWrite(t, filepath.Join(root, "empty"), "")
	mustWrite(t, filepath.Join(root, "sub", "b.txt"), "world!")
	if err := os.Symlink(filepath.Join(root, "a.txt"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		minSize int64
		want    map[string]int64
	}{
		{"skips empty and symlinks", 1, map[string]int64{"a.txt": 5, "sub/b.txt": 6}},
		{"min size filters", 6, map[string]int64{"sub/b.txt": 6}},
		{"zero keeps empty files", 0, map[string]int64{"a.txt": 5, "empty": 0, "sub/b.txt": 6}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Walk(root, Options{MinSize: tt.minSize})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]int64{}
			for _, f := range res.Files {
				rel, _ := filepath.Rel(root, f.Path)
				got[rel] = f.Size
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s: got size %d, want %d", k, got[k], v)
				}
			}
		})
	}
}

func TestWalkSkipsHardlinks(t *testing.T) {
	root := t.TempDir()
	orig := filepath.Join(root, "a.txt")
	mustWrite(t, orig, "same bytes")
	mustWrite(t, filepath.Join(root, "copy.txt"), "same bytes") // a real copy: separate inode
	for _, name := range []string{"b.txt", filepath.Join("sub", "c.txt")} {
		link := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(orig, link); err != nil {
			t.Skipf("hardlinks not supported here: %v", err)
		}
	}

	res, err := Walk(root, Options{MinSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range res.Files {
		rel, _ := filepath.Rel(root, f.Path)
		got[rel] = true
	}
	// WalkDir visits in lexical order, so a.txt is the path kept; b.txt and
	// sub/c.txt are the same inode and must be skipped. copy.txt is a genuine
	// duplicate on its own inode and must stay.
	if len(got) != 2 || !got["a.txt"] || !got["copy.txt"] {
		t.Fatalf("files = %v, want a.txt and copy.txt", got)
	}
	if len(res.Hardlinks) != 2 {
		t.Fatalf("hardlinks = %v, want 2", res.Hardlinks)
	}
}

func TestWalkMissingRoot(t *testing.T) {
	if _, err := Walk(filepath.Join(t.TempDir(), "nope"), Options{}); err == nil {
		t.Fatal("want error for missing root")
	}
}

func TestWalkUnreadableDirIsNotFatal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "ok.txt"), "fine")
	locked := filepath.Join(root, "locked")
	mustWrite(t, filepath.Join(locked, "secret.txt"), "hidden")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })

	res, err := Walk(root, Options{MinSize: 1})
	if err != nil {
		t.Fatalf("walk should not fail: %v", err)
	}
	if len(res.Files) != 1 || len(res.Errors) != 1 {
		t.Fatalf("want 1 file and 1 error, got %d files, %v", len(res.Files), res.Errors)
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStateFieldsRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	os.WriteFile(p, []byte("abc"), 0o640)
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	s := StateOf(info)
	back := StateFromFields(s.Fields())
	if !back.Same(s) || !s.Same(back) {
		t.Fatalf("State changed through Fields: %+v vs %+v", s, back)
	}
	res, _ := Walk(filepath.Dir(p), Options{})
	if len(res.Files) != 1 || res.Files[0].Mode != 0o640 {
		t.Fatalf("Walk mode = %v, want 0640", res.Files[0].Mode)
	}
}
