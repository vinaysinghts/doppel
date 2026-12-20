package evalset

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestRunMetrics(t *testing.T) {
	cases := []Case{
		{Question: "q1", Relevant: []string{"a"}}, // found at rank 1
		{Question: "q2", Relevant: []string{"b"}}, // found at rank 2
		{Question: "q3", Relevant: []string{"c"}}, // found at rank 4
		{Question: "q4", Relevant: []string{"z"}}, // not found
	}
	results := map[string][]string{
		"q1": {"a", "x", "y", "w", "v"},
		"q2": {"x", "b", "y", "w", "v"},
		"q3": {"x", "y", "w", "c", "v"},
		"q4": {"x", "y", "w", "v", "u"},
	}
	res, err := Run(cases, func(q string, k int) []string { return results[q][:k] }, []int{1, 3, 5})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]float64{1: 0.25, 3: 0.5, 5: 0.75}
	for k, w := range want {
		if res.RecallAt[k] != w {
			t.Errorf("recall@%d = %v, want %v", k, res.RecallAt[k], w)
		}
	}
	wantMRR := (1 + 0.5 + 0.25 + 0) / 4
	if math.Abs(res.MRR-wantMRR) > 1e-9 {
		t.Errorf("MRR = %v, want %v", res.MRR, wantMRR)
	}
	if len(res.Misses) != 1 || res.Misses[0].Case.Question != "q4" {
		t.Errorf("misses = %+v, want only q4", res.Misses)
	}
}

func TestLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "e.jsonl")
	body := "# comment\n\n{\"question\": \"q\", \"relevant\": [\"a\", \"b\"]}\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cases, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 1 || len(cases[0].Relevant) != 2 {
		t.Fatalf("cases = %+v", cases)
	}
}

func TestLoadRejectsIncompleteCases(t *testing.T) {
	p := filepath.Join(t.TempDir(), "e.jsonl")
	if err := os.WriteFile(p, []byte("{\"question\": \"no answers\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("a case without relevant IDs was accepted")
	}
}

// Every ID in the shipped eval set must exist in the shipped corpus, or a
// typo would silently count as a miss.
func TestShippedEvalsReferenceRealDocs(t *testing.T) {
	cases, err := Load("../../testdata/triage/evals.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("../../testdata/triage/incidents")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, e := range entries {
		ids[e.Name()[:len(e.Name())-len(filepath.Ext(e.Name()))]] = true
	}
	for _, c := range cases {
		for _, id := range c.Relevant {
			if !ids[id] {
				t.Errorf("question %q points at unknown document %q", c.Question, id)
			}
		}
	}
}
