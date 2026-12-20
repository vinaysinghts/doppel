// Package evalset measures retrieval quality against questions with known
// answers. Every change to search (BM25 tuning, embeddings, hybrid, reranking)
// is judged by these numbers, not by trying a few queries by hand.
//
// File format: JSON Lines, one case per line:
//
//	{"question": "backup fails with no space left", "relevant": ["inc-003"]}
package evalset

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Case is one question and the document IDs that answer it.
type Case struct {
	Question string   `json:"question"`
	Relevant []string `json:"relevant"`
}

// Load reads cases from a JSON Lines file. Blank lines and lines starting with
// "#" are ignored, so the file can carry comments.
func Load(path string) ([]Case, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cases []Case
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var c Case
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		if c.Question == "" || len(c.Relevant) == 0 {
			return nil, fmt.Errorf("%s:%d: need a question and at least one relevant ID", path, n)
		}
		cases = append(cases, c)
	}
	return cases, sc.Err()
}

// Searcher returns document IDs, best first.
type Searcher func(question string, k int) []string

// Result summarises a run.
type Result struct {
	Cases    int
	RecallAt map[int]float64 // k → fraction of cases with a relevant doc in the top k
	MRR      float64         // mean of 1/rank of the first relevant doc (0 if none in top max k)
	Misses   []Miss          // cases with no relevant doc in the top max k
}

// Miss records a failed case, for reading and fixing.
type Miss struct {
	Case Case
	Got  []string
}

// Run scores search over cases at each k in ks.
//
// recall@k: did a relevant document appear in the top k? It matters because
// the LLM only sees the top k: anything below is invisible to it.
// MRR: how high was the first relevant one? Rank 1 scores 1, rank 2 scores
// 0.5, rank 3 scores 0.33.
func Run(cases []Case, search Searcher, ks []int) (Result, error) {
	if len(cases) == 0 || len(ks) == 0 {
		return Result{}, errors.New("need at least one case and one k")
	}
	maxK := 0
	for _, k := range ks {
		maxK = max(maxK, k)
	}
	res := Result{Cases: len(cases), RecallAt: map[int]float64{}}
	for _, c := range cases {
		relevant := map[string]bool{}
		for _, id := range c.Relevant {
			relevant[id] = true
		}
		got := search(c.Question, maxK)
		first := 0 // 1-based rank of first relevant hit; 0 = none
		for i, id := range got {
			if relevant[id] {
				first = i + 1
				break
			}
		}
		for _, k := range ks {
			if first > 0 && first <= k {
				res.RecallAt[k]++
			}
		}
		if first > 0 {
			res.MRR += 1 / float64(first)
		} else {
			res.Misses = append(res.Misses, Miss{Case: c, Got: got})
		}
	}
	n := float64(len(cases))
	for k := range res.RecallAt {
		res.RecallAt[k] /= n
	}
	for _, k := range ks { // report 0, not absent, for ks nobody hit
		if _, ok := res.RecallAt[k]; !ok {
			res.RecallAt[k] = 0
		}
	}
	res.MRR /= n
	return res, nil
}
