package search

import (
	"reflect"
	"testing"
)

func TestTokenize(t *testing.T) {
	got := Tokenize("Write chunk: No space left (ENOSPC) in vmkernel.log; io_timeout x2. The end.")
	want := []string{"write", "chunk", "no", "space", "left", "enospc", "vmkernel.log", "io_timeout", "x2", "end"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Tokenize =\n %v\nwant\n %v", got, want)
	}
}

func TestSearchRanksRareTermsFirst(t *testing.T) {
	ix := NewBM25([]string{
		"backup failed with ENOSPC on the store", // 0: has the rare word
		"backup completed, backup verified",      // 1: only the common word
		"replication lag on the WAN link",        // 2: unrelated
	})
	hits := ix.Search("backup ENOSPC", 3)
	if len(hits) != 2 || hits[0].Doc != 0 || hits[1].Doc != 1 {
		t.Fatalf("hits = %+v, want doc 0 then doc 1, and no doc 2", hits)
	}
}

func TestSearchPenalisesLongDocuments(t *testing.T) {
	short := "disk rebuild failed"
	long := "disk rebuild failed " + repeat("unrelated filler words here ", 50)
	hits := NewBM25([]string{long, short, "other text entirely"}).Search("rebuild", 2)
	if len(hits) != 2 || hits[0].Doc != 1 {
		t.Fatalf("hits = %+v, want the short document first", hits)
	}
}

func TestSearchNoOverlapReturnsNothing(t *testing.T) {
	if hits := NewBM25([]string{"alpha beta", "gamma delta"}).Search("zeta", 5); len(hits) != 0 {
		t.Fatalf("hits = %+v, want none", hits)
	}
}

func TestSearchIsDeterministic(t *testing.T) {
	ix := NewBM25([]string{"same words", "same words", "same words"})
	for i := 0; i < 20; i++ {
		hits := ix.Search("same", 3)
		if hits[0].Doc != 0 || hits[1].Doc != 1 || hits[2].Doc != 2 {
			t.Fatalf("tie order changed: %+v", hits)
		}
	}
}

func repeat(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}
