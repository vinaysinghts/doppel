package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Docs that are checked by hand go stale. This compares what can be compared.
func TestDocsMatchTheCode(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join("../..", p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	const module = "github.com/vinaysinghts/doppel/"
	out, err := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, "../../...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	var code []string
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		for i := 1; i < len(f); i++ {
			if to, ours := strings.CutPrefix(f[i], module); ours {
				code = append(code, strings.TrimPrefix(f[0], module)+" --> "+to)
			}
		}
	}

	_, sec, ok := strings.Cut(read("docs/architecture.md"), "\n## 2. ")
	if !ok {
		t.Fatal("no section 2 in docs/architecture.md")
	}
	sec, _, _ = strings.Cut(sec, "\n## 3. ")
	names := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+)\["((?:cmd|internal)/\w+)`).FindAllStringSubmatch(sec, -1) {
		names[m[1]] = m[2]
	}
	var drawn []string
	for _, m := range regexp.MustCompile(`(\w+) --> (\w+)`).FindAllStringSubmatch(sec, -1) {
		drawn = append(drawn, names[m[1]]+" --> "+names[m[2]])
	}
	for _, e := range code {
		if !slices.Contains(drawn, e) {
			t.Errorf("docs/architecture.md, section 2 lacks %s", e)
		}
	}
	for _, e := range drawn {
		if !slices.Contains(code, e) {
			t.Errorf("docs/architecture.md, section 2 has %s, the code doesn't", e)
		}
	}

	codeMap := read("docs/code-map.md")
	for _, glob := range []string{"cmd/*/*.go", "internal/*/*.go", "deploy/*/*.sh", ".devcontainer/*.sh"} {
		files, _ := filepath.Glob(filepath.Join("../..", glob))
		for _, f := range files {
			if !strings.HasSuffix(f, "_test.go") && !strings.Contains(codeMap, filepath.Base(f)) {
				t.Errorf("docs/code-map.md doesn't mention %s", strings.TrimPrefix(f, "../../"))
			}
		}
	}
}
