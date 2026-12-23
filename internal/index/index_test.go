package index

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/vinaysinghts/doppel/internal/segment"
)

func fp(i int) segment.Fingerprint { return sha256.Sum256([]byte(fmt.Sprint(i))) }

func TestAddFirstWins(t *testing.T) {
	ix := New(0)
	a := segment.Location{Segment: 1, Offset: 0, Length: 10}
	b := segment.Location{Segment: 2, Offset: 99, Length: 10}
	if !ix.Add(fp(1), a) {
		t.Fatal("first Add returned false")
	}
	if ix.Add(fp(1), b) {
		t.Fatal("second Add of the same fingerprint returned true")
	}
	if got, ok := ix.Get(fp(1)); !ok || got != a {
		t.Fatalf("Get = %+v, %v; want the first location", got, ok)
	}
	if _, ok := ix.Get(fp(2)); ok {
		t.Fatal("Get of an absent fingerprint succeeded")
	}
}

func sample(n int) Checkpoint {
	c := Checkpoint{Covers: segment.Position{Segment: 3, Offset: 12345}}
	for i := 0; i < n; i++ {
		c.Entries = append(c.Entries, Entry{fp(i), segment.Location{Segment: uint32(i%3 + 1), Offset: int64(i * 100), Length: uint32(i)}})
	}
	return c
}

func TestCheckpointRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.ckpt")
	want := sample(1000)
	if err := WriteCheckpoint(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadCheckpoint(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Covers != want.Covers || len(got.Entries) != 1000 {
		t.Fatalf("covers %+v, %d entries", got.Covers, len(got.Entries))
	}
	ix := FromCheckpoint(got)
	for _, e := range want.Entries {
		if loc, ok := ix.Get(e.FP); !ok || loc != e.Loc {
			t.Fatalf("entry %x lost or changed", e.FP[:4])
		}
	}
	if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("temporary file left behind")
	}
}

func TestEmptyCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.ckpt")
	if err := WriteCheckpoint(path, Checkpoint{}); err != nil {
		t.Fatal(err)
	}
	if c, err := ReadCheckpoint(path); err != nil || len(c.Entries) != 0 {
		t.Fatalf("empty checkpoint: %v, %d entries", err, len(c.Entries))
	}
}

func TestMissingCheckpoint(t *testing.T) {
	if _, err := ReadCheckpoint(filepath.Join(t.TempDir(), "nope")); !errors.Is(err, ErrNoCheckpoint) {
		t.Fatalf("err = %v, want ErrNoCheckpoint", err)
	}
}

// Any damage, anywhere, must be caught: a bad checkpoint is thrown away and
// the index rebuilt, never trusted.
func TestDamagedCheckpointDetected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.ckpt")
	if err := WriteCheckpoint(path, sample(20)); err != nil {
		t.Fatal(err)
	}
	good, _ := os.ReadFile(path)
	for i := 0; i < len(good); i += 7 {
		bad := append([]byte(nil), good...)
		bad[i] ^= 0x01
		os.WriteFile(path, bad, 0o644)
		if _, err := ReadCheckpoint(path); !errors.Is(err, ErrBadCheckpoint) {
			t.Fatalf("flip at byte %d: err = %v, want ErrBadCheckpoint", i, err)
		}
	}
	for _, cut := range []int{0, 10, len(good) / 2, len(good) - 1} {
		os.WriteFile(path, good[:cut], 0o644)
		if _, err := ReadCheckpoint(path); !errors.Is(err, ErrBadCheckpoint) {
			t.Fatalf("cut to %d bytes: err = %v, want ErrBadCheckpoint", cut, err)
		}
	}
}

// A crash during WriteCheckpoint leaves the old file plus a stray .tmp: the
// old checkpoint must still load.
func TestStrayTempFileIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.ckpt")
	WriteCheckpoint(path, sample(5))
	os.WriteFile(path+".tmp", []byte("half a checkpoint"), 0o644)
	if c, err := ReadCheckpoint(path); err != nil || len(c.Entries) != 5 {
		t.Fatalf("old checkpoint unreadable after a crashed write: %v", err)
	}
	if err := WriteCheckpoint(path, sample(6)); err != nil {
		t.Fatal(err)
	}
	if c, _ := ReadCheckpoint(path); len(c.Entries) != 6 {
		t.Fatal("new checkpoint not written over the stray temp file")
	}
}

// BenchmarkMemoryPerEntry reports what one index entry costs in RAM. Multiply
// by your unique chunk count to see when an in-memory index stops fitting.
func BenchmarkMemoryPerEntry(b *testing.B) {
	const n = 1_000_000
	for i := 0; i < b.N; i++ {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		ix := New(0)
		for j := 0; j < n; j++ {
			ix.Add(fp(j), segment.Location{Segment: 1, Offset: int64(j), Length: 1})
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		b.ReportMetric(float64(after.HeapAlloc-before.HeapAlloc)/n, "bytes/entry")
		runtime.KeepAlive(ix)
	}
}

func TestDeleteAndReplace(t *testing.T) {
	ix := New(0)
	a := segment.Location{Segment: 1, Offset: 0, Length: 5}
	b := segment.Location{Segment: 9, Offset: 44, Length: 5}
	ix.Add(fp(1), a)
	if ix.Replace(fp(1), b, a) {
		t.Fatal("Replace succeeded with the wrong old location")
	}
	if !ix.Replace(fp(1), a, b) {
		t.Fatal("Replace failed with the right old location")
	}
	if got, _ := ix.Get(fp(1)); got != b {
		t.Fatalf("after Replace: %+v", got)
	}
	if ix.Replace(fp(2), a, b) {
		t.Fatal("Replace of an absent fingerprint succeeded")
	}
	loc, _ := ix.Get(fp(1))
	e := []Entry{{fp(1), loc}}
	ix.MarkPrunable(e)
	ix.Sweep(ix.Claim(e))
	if _, ok := ix.Get(fp(1)); ok || ix.Len() != 0 {
		t.Fatal("Delete left the entry")
	}
}
