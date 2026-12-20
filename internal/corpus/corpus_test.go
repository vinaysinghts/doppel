package corpus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeDoc(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	writeDoc(t, dir, "inc-002.md", "# Second\nkind: incident\nTags: a, b\n---\nbody two\n")
	writeDoc(t, dir, "inc-001.md", "\n# First\n---\nline one\nline two\n")
	writeDoc(t, dir, "notes.txt", "ignored: not markdown")

	docs, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 2 || docs[0].ID != "inc-001" || docs[1].ID != "inc-002" {
		t.Fatalf("docs = %+v, want inc-001 then inc-002", docs)
	}
	if docs[1].Meta["kind"] != "incident" || docs[1].Meta["tags"] != "a, b" {
		t.Errorf("meta = %v (keys should be lowercased)", docs[1].Meta)
	}
	if docs[0].Body != "line one\nline two\n" {
		t.Errorf("body = %q", docs[0].Body)
	}
	if !strings.HasPrefix(docs[0].Text(), "First\n") {
		t.Errorf("Text() should start with the title, got %q", docs[0].Text())
	}
}

func TestLoadRejectsBadFiles(t *testing.T) {
	for name, body := range map[string]string{
		"no title":      "kind: incident\n---\nbody\n",
		"bad meta line": "# Title\nthis has no colon\n---\nbody\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeDoc(t, dir, "x.md", body)
			if _, err := Load(dir); err == nil {
				t.Fatal("Load succeeded, want error")
			}
		})
	}
}

func TestLoadRejectsDuplicateIDs(t *testing.T) {
	dir := t.TempDir()
	writeDoc(t, dir, "inc-001.md", "# A\n---\n")
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDoc(t, filepath.Join(dir, "sub"), "inc-001.md", "# B\n---\n")
	if _, err := Load(dir); err == nil {
		t.Fatal("two files with the same ID were accepted; eval sets refer to IDs")
	}
}

// The shipped test corpus must always load: the eval set depends on it.
func TestShippedCorpusLoads(t *testing.T) {
	docs, err := Load("../../testdata/triage/incidents")
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) < 10 {
		t.Fatalf("only %d documents", len(docs))
	}
}
