package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vinaysinghts/doppel/internal/store"
)

// sealedStore ingests a tree and makes sure its records sit in a sealed
// segment, where damage stays put. (In the active one, Open would cut it off.)
func sealedStore(t *testing.T) (st, seg string) {
	t.Helper()
	st = filepath.Join(t.TempDir(), "st")
	doppel(t, "ingest", "-store", st, "-log-level", "error", makeTree(t))
	s, _, err := store.Open(st, store.Options{MaxSegmentBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	b := s.NewBatch()
	if _, _, err := b.Add([]byte("starts a new segment")); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return st, filepath.Join(st, "log", "seg-00000001.log")
}

func flip(t *testing.T, path string, at int64) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[at] ^= 1
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Verify used to stop at the first damaged record with a bare error: nothing
// after it was checked, and the damage was never counted, so the alert on
// damaged chunks could not fire.
func TestVerifyCountsAllDamage(t *testing.T) {
	st, seg := sealedStore(t)
	flip(t, seg, 60) // data of the first record
	info, _ := os.Stat(seg)
	flip(t, seg, info.Size()/2) // and one far behind it

	srv, m := startUI(t)
	r := runJob(t, srv, m, map[string]any{"kind": "verify", "store": st})
	if r.Status != "failed" || result(r, "bad") != 2 || result(r, "missing") < 1 || result(r, "records") < 3 {
		t.Fatalf("status %s, bad %d, missing %d, records %d", r.Status, result(r, "bad"), result(r, "missing"), result(r, "records"))
	}
	if n := scrape(t, srv)[`doppel_verify_damaged_chunks_total{practice="false"}`]; n < 2 {
		t.Errorf("damage metric is %v: the alert would stay silent", n)
	}
}

func TestVerifyFindsLostSegment(t *testing.T) {
	st, seg := sealedStore(t)
	if err := os.Remove(seg); err != nil {
		t.Fatal(err)
	}
	var out, logs bytes.Buffer
	if code := run(context.Background(), []string{"verify", "-store", st}, &out, &logs); code == 0 {
		t.Fatalf("a store without its data verified:\n%s", out.String())
	}
	if !strings.Contains(logs.String(), "verify finished") {
		t.Errorf("no final result logged:\n%s", logs.String())
	}
}

// A mistyped path or an unplugged disk must not verify as "0 bad", and must
// not leave a new, empty store behind.
func TestCommandsRefuseMissingStore(t *testing.T) {
	st := filepath.Join(t.TempDir(), "typo")
	for _, args := range [][]string{
		{"verify", "-store", st}, {"stats", "-store", st}, {"gc", "-store", st},
		{"restore", "-store", st, "-to", t.TempDir()},
	} {
		var out, errs bytes.Buffer
		if code := run(context.Background(), args, &out, &errs); code != 1 || !strings.Contains(errs.String(), "no ") {
			t.Errorf("%s: exit %d, %s", args[0], code, errs.String())
		}
	}
	if _, err := os.Stat(st); !os.IsNotExist(err) {
		t.Error("a store was created")
	}
}

func TestVerifyWorkersAgree(t *testing.T) {
	st, _ := sealedStore(t)
	var first string
	for _, w := range []string{"1", "8"} {
		out := doppel(t, "verify", "-store", st, "-workers", w, "-log-level", "error")
		i := strings.Index(out, "bad;")
		if first == "" {
			first = out[i:]
		} else if out[i:] != first {
			t.Errorf("1 worker: %s\n8 workers: %s", first, out[i:])
		}
	}
}
