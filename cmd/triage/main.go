// Command triage searches past incidents and runbooks, and measures how well
// that search works.
//
//	triage search [-corpus DIR] [-k 3] "query words"
//	triage logs   [-corpus DIR] [-k 3] [-since 24h]      what does the last failed doppel run resemble?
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
	"time"

	"github.com/vinaysinghts/doppel/internal/corpus"
	"github.com/vinaysinghts/doppel/internal/evalset"
	"github.com/vinaysinghts/doppel/internal/runlog"
	"github.com/vinaysinghts/doppel/internal/search"
)

const (
	defaultCorpus = "testdata/triage/incidents"
	defaultEvals  = "testdata/triage/evals.jsonl"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: triage search|logs|eval [flags]")
		return 2
	}
	switch args[0] {
	case "search":
		return runSearch(args[1:], stdout, stderr)
	case "logs":
		return runLogs(args[1:], stdout, stderr)
	case "eval":
		return runEval(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "triage: unknown command %q (want search, logs or eval)\n", args[0])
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
	printHits(stdout, docs, ix, query, *k)
	return 0
}

func printHits(stdout io.Writer, docs []corpus.Document, ix *search.BM25, query string, k int) {
	hits := ix.Search(query, k)
	if len(hits) == 0 {
		fmt.Fprintln(stdout, "no matches")
		return
	}
	for i, h := range hits {
		d := docs[h.Doc]
		fmt.Fprintf(stdout, "%d. %-12s %5.2f  %s\n", i+1, d.ID, h.Score, d.Title)
	}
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

// runLogs takes the last failed doppel run from the logs and searches for
// incidents like it.
func runLogs(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("logs", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("corpus", defaultCorpus, "folder of incident .md files")
	k := fl.Int("k", 3, "results to show")
	since := fl.Duration("since", 24*time.Hour, "how far back to look")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	bad := map[string][]string{} // run ID to what went wrong in it
	last := runlog.Line{}
	err := runlog.Read(runlog.Dir(), time.Now().Add(-*since), func(l runlog.Line) {
		switch {
		case l.Msg == "command failed" || l.Msg == "command crashed":
			last = l
			if e := l.Str("error") + l.Str("panic"); e != "" {
				bad[l.Run] = append(bad[l.Run], e)
			}
		case (l.Level == "ERROR" || l.Level == "WARN") && len(bad[l.Run]) < 20:
			bad[l.Run] = append(bad[l.Run], l.Msg+" "+l.Str("err"))
		}
	})
	if err != nil {
		fmt.Fprintf(stderr, "triage: %v\n", err)
		return 1
	}
	if last.Run == "" {
		fmt.Fprintf(stdout, "no failed run in the last %s\n", *since)
		return 0
	}
	docs, ix, err := index(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "triage: %v\n", err)
		return 1
	}
	query := strings.Join(bad[last.Run], " ")
	fmt.Fprintf(stdout, "run %s (doppel %s) failed at %s:\n  %s\n\n", last.Run, last.Cmd, last.Time.Local().Format("2006-01-02 15:04:05"), strings.Join(bad[last.Run], "\n  "))
	printHits(stdout, docs, ix, query, *k)
	fmt.Fprintf(stdout, "\nthe whole run: doppel logs -run %s\n", last.Run)
	return 0
}
