package zips

import (
	"archive/zip"
	"bytes"
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
)

func blob(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func write(t *testing.T, path string, b []byte) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeZip(t *testing.T, method uint16, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	w.Create("folder/")
	for name, b := range files {
		f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		f.Write(b)
	}
	w.Close()
	return buf.Bytes()
}

func check(t *testing.T, dir string) map[string]Zip {
	t.Helper()
	sc, err := scan.Walk(dir, scan.Options{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := Check(context.Background(), sc.Files, hashing.SHA256, 3)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Zip{}
	for _, z := range res.Zips {
		out[filepath.Base(z.Path)] = z
	}
	return out
}

func TestCoveredAndNot(t *testing.T) {
	dir := t.TempDir()
	a, b, only := blob(1, 50_000), blob(2, 70_000), blob(3, 60_000)
	twin := append([]byte{}, a...) // same size as a, one byte different
	twin[25_000] ^= 1
	write(t, dir+"/photos/a.jpg", a)
	write(t, dir+"/photos/renamed.jpg", b)
	write(t, dir+"/stored.zip", makeZip(t, zip.Store, map[string][]byte{"folder/a.jpg": a, "b.jpg": b}))
	write(t, dir+"/DEFLATED.ZIP", makeZip(t, zip.Deflate, map[string][]byte{"a.jpg": a}))
	write(t, dir+"/partial.zip", makeZip(t, zip.Store, map[string][]byte{"a.jpg": a, "only.jpg": only}))
	write(t, dir+"/twin.zip", makeZip(t, zip.Store, map[string][]byte{"twin.jpg": twin}))
	got := check(t, dir)
	if z := got["stored.zip"]; !z.Covered() || z.Files != 2 {
		t.Errorf("stored: %+v", z)
	}
	if z := got["DEFLATED.ZIP"]; !z.Covered() {
		t.Errorf("deflated: %+v", z)
	}
	if z := got["partial.zip"]; z.Covered() || len(z.Missing) != 1 || z.Missing[0] != "only.jpg" || z.MissingBytes != 60_000 {
		t.Errorf("partial: %+v", z)
	}
	if z := got["twin.zip"]; z.Covered() {
		t.Error("a file of the same size with one byte changed was taken for a copy")
	}
}

// Two zips that hold the same photo don't cover each other: believing they
// did, someone could delete both.
func TestZipsDoNotCoverEachOther(t *testing.T) {
	dir := t.TempDir()
	z := makeZip(t, zip.Store, map[string][]byte{"a.jpg": blob(1, 5000)})
	write(t, dir+"/one.zip", z)
	write(t, dir+"/two.zip", z)
	for name, z := range check(t, dir) {
		if z.Covered() {
			t.Errorf("%s reported covered", name)
		}
	}
}

func TestDoubtMeansNotCovered(t *testing.T) {
	dir := t.TempDir()
	a := blob(1, 50_000)
	write(t, dir+"/a.jpg", a)
	good := makeZip(t, zip.Store, map[string][]byte{"a.jpg": a})

	broken := append([]byte{}, good...)
	broken[len(broken)/2] ^= 1 // inside the photo
	write(t, dir+"/broken.zip", broken)
	write(t, dir+"/cut.zip", good[:len(good)/2])
	write(t, dir+"/text.zip", []byte("not a zip"))

	locked := append([]byte{}, good...)
	i := bytes.LastIndex(locked, []byte("PK\x01\x02a")[:4]) // last directory entry: a.jpg
	locked[i+8] |= 1                                        // the "encrypted" flag
	write(t, dir+"/locked.zip", locked)

	got := check(t, dir)
	for name, want := range map[string]string{"broken.zip": "damaged", "cut.zip": "zip", "text.zip": "zip", "locked.zip": "password"} {
		if z := got[name]; z.Covered() || !strings.Contains(z.Problem, want) {
			t.Errorf("%s: covered %v, problem %q", name, z.Covered(), z.Problem)
		}
	}
}

func TestCancel(t *testing.T) {
	dir := t.TempDir()
	write(t, dir+"/a.jpg", blob(1, 5000))
	write(t, dir+"/a.zip", makeZip(t, zip.Store, map[string][]byte{"a.jpg": blob(1, 5000)}))
	sc, _ := scan.Walk(dir, scan.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Check(ctx, sc.Files, hashing.SHA256, 2); err != context.Canceled {
		t.Fatalf("err %v", err)
	}
}
