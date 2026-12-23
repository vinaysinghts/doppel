package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vinaysinghts/doppel/internal/dupes"
	"github.com/vinaysinghts/doppel/internal/hashing"
	"github.com/vinaysinghts/doppel/internal/scan"
	"github.com/vinaysinghts/doppel/internal/store"
	"github.com/vinaysinghts/doppel/internal/units"
)

func folderHash(t *testing.T, dir string) (string, int64) {
	t.Helper()
	sc, err := scan.Walk(dir, scan.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var all bytes.Buffer
	var size int64
	for _, f := range sc.Files {
		b, _ := os.ReadFile(f.Path)
		rel, _ := filepath.Rel(dir, f.Path)
		fp := store.Fingerprint(b)
		all.WriteString(rel)
		all.Write(fp[:])
		size += f.Size
	}
	fp := store.Fingerprint(all.Bytes())
	return string(fp[:]), size
}

func TestTestdataIsRepeatableAndTellsTheTruth(t *testing.T) {
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	out := doppel(t, "testdata", "-to", a, "-size", "20MiB", "-seed", "7")
	doppel(t, "testdata", "-to", b, "-size", "20MiB", "-seed", "7")
	ha, size := folderHash(t, a)
	if hb, _ := folderHash(t, b); ha != hb {
		t.Fatal("the same seed made different folders")
	}
	// What it promises for whole files is what dupfind's code finds.
	sc, _ := scan.Walk(a, scan.Options{MinSize: 1})
	res, err := dupes.Find(context.Background(), sc.Files, dupes.Options{NewHash: func() dupes.HashFunc { return hashing.NewHasher().File }})
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(a, markerName))
	if err != nil {
		t.Fatal(err)
	}
	if want := units.Bytes(size - st.Size() - res.Stats.WastedBytes); !strings.Contains(out, "whole files only:   "+want) {
		t.Errorf("dupfind says %s would be stored:\n%s", want, out)
	}

	doppel(t, "testdata", "-to", a, "-change", "10")
	doppel(t, "testdata", "-to", b, "-change", "10")
	after, _ := folderHash(t, a)
	if hb, _ := folderHash(t, b); after != hb || after == ha {
		t.Fatal("-change is not repeatable, or changed nothing")
	}
}

func TestTestdataLeavesOtherFoldersAlone(t *testing.T) {
	dir := makeTree(t)
	before, _ := folderHash(t, dir)
	for _, args := range [][]string{{"-change", "50"}, {"-size", "1MiB"}} {
		var o, e bytes.Buffer
		if code := run(context.Background(), append([]string{"testdata", "-to", dir}, args...), &o, &e); code != 1 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	if after, _ := folderHash(t, dir); after != before {
		t.Fatal("a folder that is not test data was changed")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"500MB": 500e6, "2GiB": 2 << 30, "1.5 k": 1536, "77": 77} {
		if n, err := parseSize(in); err != nil || n != want {
			t.Errorf("%q = %d, %v", in, n, err)
		}
	}
	for _, in := range []string{"", "x", "-5MB", "9999999GiB"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}
