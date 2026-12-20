// Package search ranks documents for a query.
//
// BM25 is the keyword baseline every retrieval system is measured against
// (Robertson and Zaragoza; still the default in Elasticsearch and Lucene).
// It scores a document higher when it contains the query's rare words, often,
// without letting long documents win just by being long. Embedding search is
// added later and judged against this baseline on the same eval set.
package search

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// BM25 parameters: k1 caps how much repeating a word helps (saturation);
// b controls how much long documents are penalised. 1.2 and 0.75 are the
// standard defaults.
const (
	k1 = 1.2
	b  = 0.75
)

// Hit is one ranked result.
type Hit struct {
	Doc   int // index into the documents given to NewBM25
	Score float64
}

// BM25 is an in-memory inverted index.
type BM25 struct {
	postings map[string][]posting // term → documents containing it
	docLen   []int
	avgLen   float64
}

type posting struct {
	doc  int
	freq int
}

// NewBM25 indexes texts; Hit.Doc refers to positions in texts.
func NewBM25(texts []string) *BM25 {
	ix := &BM25{postings: map[string][]posting{}, docLen: make([]int, len(texts))}
	total := 0
	for d, text := range texts {
		counts := map[string]int{}
		for _, t := range Tokenize(text) {
			counts[t]++
			ix.docLen[d]++
		}
		total += ix.docLen[d]
		for t, n := range counts {
			ix.postings[t] = append(ix.postings[t], posting{doc: d, freq: n})
		}
	}
	if len(texts) > 0 {
		ix.avgLen = float64(total) / float64(len(texts))
	}
	return ix
}

// Search returns up to k documents, best first. Documents sharing no word with
// the query are never returned.
func (ix *BM25) Search(query string, k int) []Hit {
	n := float64(len(ix.docLen))
	scores := map[int]float64{}
	seen := map[string]bool{}
	for _, t := range Tokenize(query) {
		if seen[t] { // a repeated query word counts once
			continue
		}
		seen[t] = true
		ps := ix.postings[t]
		if len(ps) == 0 {
			continue
		}
		// idf: rare words matter more. "+1" keeps it positive for very common words.
		df := float64(len(ps))
		idf := math.Log(1 + (n-df+0.5)/(df+0.5))
		for _, p := range ps {
			tf := float64(p.freq)
			norm := 1 - b + b*float64(ix.docLen[p.doc])/ix.avgLen
			scores[p.doc] += idf * tf * (k1 + 1) / (tf + k1*norm)
		}
	}
	hits := make([]Hit, 0, len(scores))
	for d, s := range scores {
		hits = append(hits, Hit{Doc: d, Score: s})
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Doc < hits[j].Doc // deterministic ties
	})
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

// stopwords are too common to help ranking. Kept short on purpose: in logs,
// words like "not" and "no" ("no space left") carry meaning.
var stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "has": true, "how": true,
	"in": true, "is": true, "it": true, "of": true, "on": true, "or": true,
	"that": true, "the": true, "this": true, "to": true, "was": true,
	"what": true, "when": true, "which": true, "why": true, "with": true,
	"we": true, "our": true, "after": true, "did": true, "do": true, "does": true,
}

// Tokenize lowercases text and splits it into words of letters and digits.
// Underscores and dots inside a token are kept, so error codes and names like
// ENOSPC, io_timeout and vmkernel.log stay whole and stay searchable.
func Tokenize(text string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		t := strings.Trim(cur.String(), "._")
		cur.Reset()
		if len(t) >= 2 && !stopwords[t] {
			out = append(out, t)
		}
	}
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' {
			cur.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return out
}
