package main

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/manifest"
	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
)

var quiet = []string{"-log-level", "error", "-progress", "0"}

func doppel(t *testing.T, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(context.Background(), args, &out, &errOut); code != 0 {
		t.Fatalf("doppel %v: exit %d\n%s%s", args, code, out.String(), errOut.String())
	}
	return out.String()
}

func ingestQuiet(t *testing.T, storeDir, tree string, extra ...string) string {
	t.Helper()
	args := append(append([]string{"ingest", "-store", storeDir}, quiet...), extra...)
	return doppel(t, append(args, tree)...)
}

// makeTree builds files of several shapes: empty, small, multi-chunk, nested,
// and a non-default permission.
func makeTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	big := make([]byte, 600<<10)
	for i := range big {
		big[i] = byte(i*7 + i/1000)
	}
	files := map[string][]byte{
		"empty.txt":         {},
		"small.txt":         []byte("hello doppel"),
		"dir/big.bin":       big,
		"dir/deep/copy.bin": big, // same content: dedupes
		"script.sh":         []byte("#!/bin/sh\necho hi\n"),
	}
	for name, data := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Chmod(filepath.Join(root, "script.sh"), 0o755)
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	os.Chtimes(filepath.Join(root, "small.txt"), old, old)
	return root
}

// sameTree checks every file in want exists in got with the same bytes,
// permissions and modification time, and nothing extra.
func sameTree(t *testing.T, want, got string) {
	t.Helper()
	count := 0
	filepath.WalkDir(want, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(want, p)
		wi, _ := os.Stat(p)
		gi, err := os.Stat(filepath.Join(got, rel))
		if err != nil {
			t.Errorf("%s not restored: %v", rel, err)
			return nil
		}
		wb, _ := os.ReadFile(p)
		gb, _ := os.ReadFile(filepath.Join(got, rel))
		if !bytes.Equal(wb, gb) {
			t.Errorf("%s: content differs", rel)
		}
		if wi.Mode().Perm() != gi.Mode().Perm() {
			t.Errorf("%s: mode %v, want %v", rel, gi.Mode().Perm(), wi.Mode().Perm())
		}
		if !wi.ModTime().Equal(gi.ModTime()) {
			t.Errorf("%s: mtime %v, want %v", rel, gi.ModTime(), wi.ModTime())
		}
		count++
		return nil
	})
	extra := 0
	filepath.WalkDir(got, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			extra++
		}
		return nil
	})
	if extra != count {
		t.Errorf("restored %d files, source has %d", extra, count)
	}
}

func TestIngestRestoreRoundTrip(t *testing.T) {
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	out := ingestQuiet(t, st, tree)
	if !strings.Contains(out, "snapshot: ") {
		t.Fatalf("no snapshot reported:\n%s", out)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	doppel(t, append([]string{"restore", "-store", st, "-to", dest}, quiet[:2]...)...)
	sameTree(t, tree, dest)
}

// The second run must not open unchanged files, and must still produce a
// complete snapshot.
func TestIncrementalSkipsUnchangedFiles(t *testing.T) {
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	ingestQuiet(t, st, tree)

	out := ingestQuiet(t, st, tree)
	if !strings.Contains(out, "not opened: 5 files") || !strings.Contains(out, "read: 0 files") {
		t.Fatalf("second run read files it should have skipped:\n%s", out)
	}

	time.Sleep(10 * time.Millisecond) // a visible ctime/mtime change
	os.WriteFile(filepath.Join(tree, "small.txt"), []byte("hello again"), 0o644)
	out = ingestQuiet(t, st, tree)
	if !strings.Contains(out, "not opened: 4 files") || !strings.Contains(out, "read: 1 files") {
		t.Fatalf("third run should read exactly the edited file:\n%s", out)
	}
	dest := filepath.Join(t.TempDir(), "r")
	doppel(t, "restore", "-store", st, "-to", dest, "-log-level", "error")
	sameTree(t, tree, dest)

	// -full reads everything regardless.
	if out := ingestQuiet(t, st, tree, "-full"); !strings.Contains(out, "read: 5 files") {
		t.Fatalf("-full skipped files:\n%s", out)
	}
}

// Old snapshots stay restorable after the files change.
func TestRestoreOlderSnapshot(t *testing.T) {
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	ingestQuiet(t, st, tree)
	snaps, _ := snapshot.List(st)
	first := snaps[0].ID

	os.WriteFile(filepath.Join(tree, "small.txt"), []byte("version two"), 0o644)
	os.Remove(filepath.Join(tree, "script.sh"))
	ingestQuiet(t, st, tree)

	dest := filepath.Join(t.TempDir(), "old")
	doppel(t, "restore", "-store", st, "-snapshot", first, "-to", dest, "-log-level", "error")
	if b, _ := os.ReadFile(filepath.Join(dest, "small.txt")); string(b) != "hello doppel" {
		t.Fatalf("old snapshot restored %q", b)
	}
	if _, err := os.Stat(filepath.Join(dest, "script.sh")); err != nil {
		t.Fatal("deleted file missing from the old snapshot's restore")
	}
	if out := doppel(t, "snapshots", "-store", st); strings.Count(out, tree) != 2 {
		t.Fatalf("want 2 snapshots listed:\n%s", out)
	}
}

func TestRestoreOnlyPrefixAndNoOverwrite(t *testing.T) {
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	ingestQuiet(t, st, tree)
	dest := filepath.Join(t.TempDir(), "r")
	out := doppel(t, "restore", "-store", st, "-only", "dir/", "-to", dest, "-log-level", "error")
	if !strings.Contains(out, "restored 2 of 2 files") {
		t.Fatalf("-only dir/ restored the wrong set:\n%s", out)
	}
	var o, e bytes.Buffer
	if code := run(context.Background(), []string{"restore", "-store", st, "-only", "dir/", "-to", dest,
		"-log-level", "error"}, &o, &e); code == 0 {
		t.Fatal("restore over existing files succeeded without -overwrite")
	}
}

// A manifest is data: a path like ../../etc/x must never be written outside
// the restore folder.
func TestRestoreRejectsPathTraversal(t *testing.T) {
	st := filepath.Join(t.TempDir(), "store")
	s, _, err := store.Open(st, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fp, _, _ := s.Put([]byte("evil"))
	snap := snapshot.Snapshot{ID: snapshot.NewID(time.Now(), "beef"), Time: time.Now(), Root: "/x"}
	err = snapshot.WriteManifest(s, defaultParamsForTest(), &snap, func(add func(manifest.Entry) error) error {
		if err := add(manifest.Entry{Path: "../escape.txt", Mode: 0o644, Size: 4, Chunks: []segment.Fingerprint{fp}}); err != nil {
			return err
		}
		return add(manifest.Entry{Path: "ok.txt", Mode: 0o644, Size: 4, Chunks: []segment.Fingerprint{fp}})
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Save(st, snap)
	s.Close()

	parent := t.TempDir()
	dest := filepath.Join(parent, "dest")
	var o, e bytes.Buffer
	run(context.Background(), []string{"restore", "-store", st, "-to", dest}, &o, &e)
	if _, err := os.Stat(filepath.Join(parent, "escape.txt")); err == nil {
		t.Fatal("restore wrote outside the target folder")
	}
	if !strings.Contains(e.String(), "unsafe path") {
		t.Fatalf("unsafe path not logged:\n%s", e.String())
	}
	if _, err := os.Stat(filepath.Join(dest, "ok.txt")); err != nil {
		t.Fatal("safe file not restored")
	}
}

func defaultParamsForTest() chunk.Params {
	return chunk.Params{Min: 4 << 10, Avg: 16 << 10, Max: 128 << 10}
}

func TestRestoreOnlyNoMatchExplains(t *testing.T) {
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	ingestQuiet(t, st, tree)
	var o, e bytes.Buffer
	code := run(context.Background(), []string{"restore", "-store", st, "-only", "SOMEFOLDER/",
		"-to", t.TempDir(), "-log-level", "error"}, &o, &e)
	if code != 1 || !strings.Contains(e.String(), "top-level names there: dir, empty.txt") {
		t.Fatalf("exit %d, stderr:\n%s", code, e.String())
	}
}

// Forget the old snapshot, collect garbage: space comes back, the latest
// snapshot still restores exactly, the forgotten one is gone.
func TestForgetAndGC(t *testing.T) {
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	ingestQuiet(t, st, tree, "-full")
	// Replace the big files with new content, so the old chunks become garbage.
	nb := make([]byte, 700<<10)
	for i := range nb {
		nb[i] = byte(i * 13)
	}
	os.WriteFile(filepath.Join(tree, "dir/big.bin"), nb, 0o644)
	os.Remove(filepath.Join(tree, "dir/deep/copy.bin"))
	ingestQuiet(t, st, tree)
	snaps, _ := snapshot.List(st)
	if len(snaps) != 2 {
		t.Fatalf("%d snapshots", len(snaps))
	}
	if out := doppel(t, "forget", "-store", st, "-keep-last", "1"); !strings.Contains(out, "forgot 1 snapshots") {
		t.Fatalf("forget:\n%s", out)
	}
	dry := doppel(t, "gc", "-store", st, "-dry-run", "-min-garbage", "0", "-log-level", "error")
	if !strings.Contains(dry, "would free") {
		t.Fatalf("dry run:\n%s", dry)
	}
	out := doppel(t, "gc", "-store", st, "-min-garbage", "0", "-log-level", "error")
	if !strings.Contains(out, "index entries dropped") || strings.Contains(out, "WARNING") {
		t.Fatalf("gc:\n%s", out)
	}
	dest := filepath.Join(t.TempDir(), "r")
	doppel(t, "restore", "-store", st, "-to", dest, "-log-level", "error")
	sameTree(t, tree, dest)
	var o, e bytes.Buffer
	if code := run(context.Background(), []string{"restore", "-store", st, "-snapshot", snaps[0].ID,
		"-to", t.TempDir(), "-log-level", "error"}, &o, &e); code == 0 {
		t.Fatal("restored a forgotten snapshot")
	}
	doppel(t, "verify", "-store", st, "-log-level", "error")
}
