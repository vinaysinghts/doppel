package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/jobs"
	"github.com/vinaysinghts/doppel/internal/shared"
)

// Several backups at once into one store, holding many of the same files:
// each snapshot must restore exactly, and no chunk may be stored twice.
func TestParallelBackupsIntoOneStore(t *testing.T) {
	stores := shared.New(openShared(slog.New(slog.DiscardHandler)))
	defer stores.Close()
	m, err := jobs.New(t.TempDir(), func(ctx context.Context, args []string, out, errOut io.Writer) int {
		return run(shared.With(ctx, stores), args, out, errOut)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	base := t.TempDir()
	st := filepath.Join(base, "st")
	rng := rand.New(rand.NewSource(1))
	common := make([][]byte, 60)
	for i := range common {
		common[i] = make([]byte, 60_000)
		rng.Read(common[i])
	}
	wait := func(id string) jobs.Run {
		for {
			r, err := m.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if r.Finished != nil {
				return r
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	var ids []string
	for k := 0; k < 4; k++ {
		src := filepath.Join(base, fmt.Sprint("src", k))
		os.MkdirAll(src, 0o755)
		for i, b := range common {
			os.WriteFile(filepath.Join(src, fmt.Sprintf("common-%02d", i)), b, 0o644)
		}
		own := make([]byte, 200_000)
		rng.Read(own)
		os.WriteFile(filepath.Join(src, "own"), own, 0o644)
	}
	for k := 0; k < 4; k++ {
		r, err := m.Submit(jobs.Spec{Kind: jobs.Ingest, Store: st, Source: filepath.Join(base, fmt.Sprint("src", k))})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	var stored int64
	for _, id := range ids {
		r := wait(id)
		if r.Status != jobs.Done || result(r, "orphans") != 0 {
			t.Fatalf("%s: %s, %d orphans", r.Status, r.Error, result(r, "orphans"))
		}
		stored += result(r, "new_bytes")
	}
	if want := int64(60*60_000 + 4*200_000); stored != want {
		t.Errorf("stored %d bytes of file data, want %d: a chunk was written twice", stored, want)
	}
	for _, kind := range []string{jobs.GC, jobs.Verify} {
		r, err := m.Submit(jobs.Spec{Kind: kind, Store: st})
		if err != nil {
			t.Fatal(err)
		}
		if r = wait(r.ID); r.Status != jobs.Done {
			t.Fatalf("%s: %s", kind, r.Error)
		}
		if r.Result == nil {
			t.Errorf("%s: no result fields", kind)
		}
	}
	for k := 0; k < 4; k++ { // the server closed the store: a terminal command can use it
		src, out := filepath.Join(base, fmt.Sprint("src", k)), filepath.Join(base, fmt.Sprint("out", k))
		doppel(t, "restore", "-store", st, "-root", src, "-to", out, "-log-level", "error")
		for _, name := range []string{"own", "common-00", "common-59"} {
			a, _ := os.ReadFile(filepath.Join(src, name))
			b, _ := os.ReadFile(filepath.Join(out, name))
			if len(a) == 0 || !bytes.Equal(a, b) {
				t.Errorf("src%d/%s differs after restore", k, name)
			}
		}
	}
}
