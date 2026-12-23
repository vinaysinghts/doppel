package index

import (
	"runtime"
	"sync"
	"testing"

	"github.com/vinaysinghts/doppel/internal/segment"
)

func (ix *Index) flags(f segment.Fingerprint) Flags {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	return flagsOf(ix.m[f])
}

func TestFlagsFitBesideTheLength(t *testing.T) {
	if segment.MaxRecord > lengthMask {
		t.Fatalf("a record of %d bytes needs more than %d bits", segment.MaxRecord, lengthBits)
	}
	loc := segment.Location{Segment: 7, Offset: 1 << 40, Length: segment.MaxRecord}
	for f := Flags(0); f < 32; f++ {
		if x := with(loc, f); flagsOf(x) != f || bare(x) != loc {
			t.Fatalf("flags %d: %+v", f, x)
		}
	}
	if sweep != 3 {
		t.Fatal("prunable + claimed must be 1 + 2")
	}
}

func TestLifeOfAFlag(t *testing.T) {
	ix := New(0)
	at := func(i int) segment.Location { return segment.Location{Segment: 1, Offset: int64(i), Length: 10} }
	var all []Entry
	for i := 0; i < 4; i++ {
		ix.Add(fp(i), at(i))
		all = append(all, Entry{fp(i), at(i)})
	}
	ix.MarkPrunable(all)
	if loc, ok := ix.Get(fp(0)); !ok || loc != at(0) || ix.flags(fp(0)) != Prunable {
		t.Fatal("reading a prunable chunk must work and change nothing")
	}
	if loc, ok := ix.Use(fp(1)); !ok || loc != at(1) || ix.flags(fp(1)) != 0 {
		t.Fatal("using a prunable chunk must rescue it")
	}
	got := ix.Claim(all)
	if len(got) != 3 || ix.flags(fp(1)) != 0 || ix.flags(fp(0)) != 3 {
		t.Fatalf("claimed %d, flags of a claimed one %d", len(got), ix.flags(fp(0)))
	}
	if _, ok := ix.Use(fp(0)); ok {
		t.Fatal("a claimed chunk can't be used")
	}
	if _, ok := ix.Get(fp(0)); ok {
		t.Fatal("a claimed chunk can't be read")
	}
	copyAt := segment.Location{Segment: 9, Offset: 99, Length: 10}
	if !ix.Add(fp(0), copyAt) { // a backup stores it again
		t.Fatal("a claimed entry must not block a new copy")
	}
	if n := ix.Sweep(got); n != 2 {
		t.Fatalf("swept %d, want 2: the new copy must survive", n)
	}
	if loc, ok := ix.Get(fp(0)); !ok || loc != copyAt || ix.Len() != 2 {
		t.Fatal("the new copy is gone")
	}
	ix.MarkPrunable([]Entry{{fp(1), at(1)}})
	ix.Claim([]Entry{{fp(1), at(1)}})
	ix.Unmark([]Entry{{fp(1), at(1)}})
	if _, ok := ix.Use(fp(1)); !ok {
		t.Fatal("unmark must make a claimed chunk live again")
	}
	for _, e := range ix.Entries() {
		if e.Loc.Length != 10 {
			t.Fatalf("flags leaked into what is saved: %+v", e.Loc)
		}
	}
}

// For every chunk exactly one side wins: the backup may use it, or GC may
// delete it. Both would be data loss. "Claimed alone" (2) must never be seen.
func TestUseAgainstClaim(t *testing.T) {
	const n = 20_000
	ix := New(n)
	var all []Entry
	for i := 0; i < n; i++ {
		e := Entry{fp(i), segment.Location{Segment: 1, Offset: int64(i), Length: 1}}
		ix.Add(e.FP, e.Loc)
		all = append(all, e)
	}
	ix.MarkPrunable(all)
	used := make([]bool, n)
	var claimed []Entry
	var wg sync.WaitGroup
	wg.Add(3)
	meet := make(chan struct{}) // both sides start on the same chunks at the same time
	go func() {
		defer wg.Done()
		<-meet
		for i := 0; i < n; i += 8 {
			claimed = append(claimed, ix.Claim(all[i:i+8])...)
			runtime.Gosched()
		}
	}()
	go func() {
		defer wg.Done()
		close(meet)
		for i := range used {
			_, used[i] = ix.Use(fp(i))
			if i%8 == 0 {
				runtime.Gosched()
			}
		}
	}()
	go func() {
		defer wg.Done()
		ix.Each(func(_ Entry, f Flags) {
			if f == Claimed {
				t.Error("claimed without prunable")
			}
		})
	}()
	wg.Wait()
	got := map[segment.Fingerprint]bool{}
	for _, e := range claimed {
		got[e.FP] = true
	}
	for i := range used {
		if used[i] == got[fp(i)] {
			t.Fatalf("chunk %d: used %v, claimed %v", i, used[i], got[fp(i)])
		}
	}
	t.Logf("%d used, %d claimed", n-len(claimed), len(claimed))
	if len(claimed) == 0 || len(claimed) == n {
		t.Skip("one side was too fast to compete with")
	}
}
