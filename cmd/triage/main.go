// Command triage searches past incidents and runbooks, and measures how well
// that search works.
//
//	triage search [-corpus DIR] [-k 3] "query words"
//	triage eval   [-corpus DIR] [-evals FILE] [-v]
//
// This is the retrieval half of the failure-triage assistant (ADR 0008).
// Embeddings and an LLM are added on top and judged on the same eval set.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/vinaysinghts/doppel/internal/corpus"
	"github.com/vinaysinghts/doppel/internal/evalset"
	"github.com/vinaysinghts/doppel/internal/search"
)

const (
	defaultCorpus = "testdata/triage/incidents"
	defaultEvals  = "testdata/triage/evals.jsonl"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: triage search|eval [flags]")
		return 2
	}
	switch args[0] {
	case "search":
		return runSearch(args[1:], stdout, stderr)
	case "eval":
		return runEval(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "triage: unknown command %q (want search or eval)\n", args[0])
		return 2
	}
}

// index loads the corpus and builds the BM25 index over it.
func index(dir string) ([]corpus.Document, *search.BM25, error) {
	docs, err := corpus.Load(dir)
	if err != nil {
		return nil, nil, err
	}
	if len(docs) == 0 {
		return nil, nil, fmt.Errorf("no .md documents in %s", dir)
	}
	texts := make([]string, len(docs))
	for i, d := range docs {
		texts[i] = d.Text()
	}
	return docs, search.NewBM25(texts), nil
}

func runSearch(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("search", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("corpus", defaultCorpus, "folder of incident .md files")
	k := fl.Int("k", 3, "results to show")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	query := strings.Join(fl.Args(), " ")
	if query == "" {
		fmt.Fprintln(stderr, "usage: triage search [-corpus DIR] [-k N] \"query words\"")
		return 2
	}
	docs, ix, err := index(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "triage: %v\n", err)
		return 1
	}
	hits := ix.Search(query, *k)
	if len(hits) == 0 {
		fmt.Fprintln(stdout, "no matches")
		return 0
	}
	for i, h := range hits {
		d := docs[h.Doc]
		fmt.Fprintf(stdout, "%d. %-12s %5.2f  %s\n", i+1, d.ID, h.Score, d.Title)
	}
	return 0
}

func runEval(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("eval", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("corpus", defaultCorpus, "folder of incident .md files")
	evals := fl.String("evals", defaultEvals, "eval set, JSON Lines")
	verbose := fl.Bool("v", false, "show every missed question and what came back")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	docs, ix, err := index(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "triage: %v\n", err)
		return 1
	}
	cases, err := evalset.Load(*evals)
	if err != nil {
		fmt.Fprintf(stderr, "triage: %v\n", err)
		return 1
	}
	searcher := func(q string, k int) []string {
		var ids []string
		for _, h := range ix.Search(q, k) {
			ids = append(ids, docs[h.Doc].ID)
		}
		return ids
	}
	ks := []int{1, 3, 5}
	res, err := evalset.Run(cases, searcher, ks)
	if err != nil {
		fmt.Fprintf(stderr, "triage: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "BM25 on %d documents, %d questions\n", len(docs), res.Cases)
	for _, k := range ks {
		fmt.Fprintf(stdout, "recall@%d  %5.1f%%\n", k, 100*res.RecallAt[k])
	}
	fmt.Fprintf(stdout, "MRR       %.3f\n", res.MRR)
	fmt.Fprintf(stdout, "missed    %d of %d\n", len(res.Misses), res.Cases)
	if *verbose {
		for _, m := range res.Misses {
			fmt.Fprintf(stdout, "  MISS %q\n       want %v, got %v\n", m.Case.Question, m.Case.Relevant, m.Got)
		}
	}
	return 0
}
