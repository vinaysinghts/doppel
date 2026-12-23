package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/manifest"
	"github.com/vinaysinghts/doppel/internal/store"
)

var stressParams = chunk.Params{Min: 256, Avg: 1024, Max: 4096}

// content i is always the same bytes, so backups share chunks heavily.
func content(i int) []byte {
	b := make([]byte, 500+i%1500)
	rand.New(rand.NewSource(int64(i))).Read(b)
	return b
}

// Backups, restores, forgets and garbage collections at random, all at once,
// on tiny segments. Whatever snapshot exists must always restore exactly.
func TestEverythingAtOnce(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	dir := t.TempDir()
	st, _, err := store.Open(dir, store.Options{MaxSegmentBytes: 32 << 10})
	if err != nil {
		t.Fatal(err)
	}
	var backups, restores, gcs, freed, rescued, serial, late atomic.Int64
	backup := func(rng *rand.Rand) error {
		defer st.Begin()()
		n := serial.Add(1)
		s := Snapshot{ID: fmt.Sprintf("s%06d", n), Time: time.Now(), Root: "/x"}
		var entries []manifest.Entry
		for f := 0; f < 5+rng.Intn(15); f++ {
			b := st.NewBatch()
			e := manifest.Entry{Path: fmt.Sprintf("f%03d", f)}
			for c := 0; c < 1+rng.Intn(6); c++ {
				data := content(rng.Intn(300))
				if fp := store.Fingerprint(data); rng.Intn(2) == 0 { // like a skipped, unchanged file
					if _, ok := st.Use(fp); ok {
						e.Chunks, e.Size = append(e.Chunks, fp), e.Size+int64(len(data))
						continue
					}
				}
				fp, _, err := b.Add(data)
				if err != nil {
					return err
				}
				e.Chunks, e.Size = append(e.Chunks, fp), e.Size+int64(len(data))
			}
			if err := b.Commit(); err != nil {
				return err
			}
			entries = append(entries, e)
			if rng.Intn(4) == 0 {
				time.Sleep(time.Duration(rng.Intn(2000)) * time.Microsecond)
			}
		}
		if err := WriteManifest(st, stressParams, &s, func(add func(manifest.Entry) error) error {
			for _, e := range entries {
				if err := add(e); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		backups.Add(1)
		return Save(dir, s)
	}
	restore := func(id string) error {
		defer st.Begin()()
		s, err := Load(dir, id)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // forgotten before we began
		}
		if err != nil {
			return err
		}
		// A snapshot saved and forgotten during one GC may lose chunks before
		// we take them. Then the restore must fail here, before it writes; and
		// only if the snapshot is really gone.
		early := func(err error) error {
			if _, lerr := Load(dir, id); errors.Is(lerr, fs.ErrNotExist) {
				late.Add(1)
				return nil
			}
			return fmt.Errorf("%s: %w", id, err)
		}
		mr, err := OpenManifest(st, s)
		if err != nil {
			return early(err)
		}
		var files []manifest.Entry
		for {
			e, err := mr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return early(err)
			}
			for _, fp := range e.Chunks {
				if _, ok := st.Use(fp); !ok {
					return early(store.ErrNotFound)
				}
			}
			files = append(files, e)
		}
		time.Sleep(time.Millisecond) // give a GC the chance to do harm
		for _, e := range files {
			var size int64
			for _, fp := range e.Chunks {
				b, err := st.Get(fp)
				if err != nil {
					return fmt.Errorf("%s %s: chunk %x: %w", id, e.Path, fp[:4], err)
				}
				size += int64(len(b))
			}
			if size != e.Size {
				return fmt.Errorf("%s %s: %d bytes, want %d", id, e.Path, size, e.Size)
			}
		}
		restores.Add(1)
		return nil
	}
	stop := time.Now().Add(2 * time.Second)
	var wg sync.WaitGroup
	loop := func(k int, fn func(*rand.Rand) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed + int64(k)))
			for time.Now().Before(stop) && !t.Failed() {
				if err := fn(rng); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	pick := func(rng *rand.Rand) (string, error) {
		all, err := List(dir)
		if err != nil || len(all) == 0 {
			return "", err
		}
		return all[rng.Intn(len(all))].ID, nil
	}
	for k := 0; k < 3; k++ {
		loop(k, backup)
		loop(10+k, func(rng *rand.Rand) error {
			id, err := pick(rng)
			if err != nil || id == "" {
				return err
			}
			return restore(id)
		})
	}
	loop(20, func(rng *rand.Rand) error { // keep about ten
		time.Sleep(time.Duration(rng.Intn(5)) * time.Millisecond)
		all, err := List(dir)
		if err != nil || len(all) < 10 {
			return err
		}
		return Forget(dir, []string{all[rng.Intn(len(all))].ID})
	})
	loop(21, func(rng *rand.Rand) error {
		mark, _ := NewMarker(st, dir)
		rep, err := st.GC(context.Background(), mark, store.GCOptions{MinGarbage: float64(rng.Intn(4)) / 10})
		gcs.Add(1)
		freed.Add(rep.FreedBytes - rep.CopiedBytes)
		rescued.Add(int64(rep.Rescued))
		return err
	})
	wg.Wait()
	check := func(when string) {
		all, err := List(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range all {
			if err := restore(s.ID); err != nil {
				t.Errorf("%s: %v", when, err)
			}
		}
	}
	check("at the end")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if st, _, err = store.Open(dir, store.Options{MaxSegmentBytes: 32 << 10}); err != nil {
		t.Fatal(err)
	}
	check("after reopening")
	got, err := st.Get(store.Fingerprint(content(1)))
	if err == nil && !bytes.Equal(got, content(1)) {
		t.Error("wrong bytes")
	}
	st.Close()
	t.Logf("%d backups, %d restores, %d GCs freed %d KiB, %d chunks rescued, %d restores just too late", backups.Load(), restores.Load(), gcs.Load(), freed.Load()>>10, rescued.Load(), late.Load())
	if gcs.Load() == 0 || freed.Load() == 0 || backups.Load() == 0 || restores.Load() == 0 {
		t.Error("the test did not exercise everything")
	}
}
