# 0008: Failure-triage assistant: retrieval first, measured from day one

**Status:** accepted (AI track, started 21 Dec 2026, in parallel with the storage engine)

## Problem
When a backup or storage job fails, engineers ask: "has this happened before,
and what fixed it?" The answer usually exists in past incident write-ups and
runbooks, but finding it depends on knowing the right words. An assistant that
finds the right past incident and explains it is the AI layer of doppel; the
documents will eventually be stored in doppel itself.

## Decision
Build it in this order, each step judged on the same eval set:
1. **Corpus + eval set + keyword baseline (BM25)** — done in this step.
2. **Distractors**: grow the corpus so the eval means something (below).
3. **Embeddings** and **hybrid search** (BM25 + vectors, merged with reciprocal
   rank fusion); keep a change only if recall@3 improves.
4. **Answer generation** with an LLM: cite document IDs, and say "no matching
   incident" instead of guessing when retrieval finds nothing relevant.
5. **Tool calling**: `search_incidents`, `get_document`, later `search_logs`
   over objects in doppel.

Why retrieval first: the LLM only sees what retrieval returns. If the right
incident isn't in the top k, no prompt can fix the answer.

Why BM25 first: it is the baseline every retrieval system is measured against.
Without it, "embeddings improved search" can't be claimed.

## Metrics
- **recall@k**: share of questions with a relevant document in the top k. k=3 is
  the main number: roughly what fits in the prompt.
- **MRR**: mean of 1/rank of the first relevant document.
- Misses are printed (`triage eval -v`) so they can be read, not just counted.

## First result, and why it doesn't count
14 synthetic documents, 24 questions (12 easy, 12 paraphrased):
recall@1 95.8%, recall@3 100%, MRR 0.979.

**This is a too-easy test, not a good search.** With 14 documents, even a random
top 3 is right 21% of the time, and ordinary words ("nightly", "jobs") are rare
enough to point at the answer. A real incident archive has thousands of
similar-looking documents. Next step: add hundreds of distractors (similar
domain, wrong answer) and re-measure; expect paraphrased questions to fail
first, which is what embeddings must fix.

## Data rules
- The repo is public: no employer data, logs, hostnames or customer details.
- Shipped corpus is synthetic and labelled as such. Real-world documents
  (e.g. public issue trackers) are fetched locally and git-ignored, never
  committed.
- Eval-set integrity is tested: every referenced document ID must exist
  (`TestShippedEvalsReferenceRealDocs`), so a typo can't hide as a "miss".

## Interview angle
"I built the eval set before the model. The first score was 100%, and the
right conclusion was that the test was too easy: 14 documents, no
distractors. Retrieval quality is measured with recall@k against a keyword
baseline, and every change has to beat it on the same questions."
