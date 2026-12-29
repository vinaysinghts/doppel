package main

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/vinaysinghts/doppel/internal/runlog"
)

// Tests must not write to the user's own logs.
func TestMain(m *testing.M) {
	if os.Getenv("DOPPEL_TEST_MAIN") != "" { // a test started us as the real program
		main()
	}
	os.Setenv(runlog.EnvDir, "off")
	os.Exit(m.Run())
}

func TestEveryRunLeavesALog(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(runlog.EnvDir, dir)
	st := filepath.Join(t.TempDir(), "st")
	doppel(t, "ingest", "-store", st, "-log-level", "error", makeTree(t)) // silent in the terminal, not in the file
	var out, errs bytes.Buffer
	if code := run(context.Background(), []string{"verify", "-store", st + "-typo"}, &out, &errs); code != 1 {
		t.Fatal(code)
	}
	list := doppel(t, "logs")
	if !regexp.MustCompile(`(?m)  ok\n    doppel ingest `).MatchString(list) || !strings.Contains(list, "FAILED: no store in "+st+"-typo") {
		t.Fatalf("list of runs:\n%s", list)
	}
	id := regexp.MustCompile(`([0-9a-f]{8})  \S+ +ok`).FindStringSubmatch(list)[1]
	one := doppel(t, "logs", "-run", id)
	for _, want := range []string{"command started", "ingest started", "snapshot saved", "command finished"} {
		if !strings.Contains(one, want) {
			t.Errorf("%q missing from the run's log:\n%s", want, one)
		}
	}
	if strings.Contains(one, "-typo") {
		t.Error("another run's lines are mixed in")
	}
	if f := doppel(t, "logs", "-run", "last-failed"); !strings.Contains(f, "command failed") || strings.Contains(f, "ingest started") {
		t.Errorf("last failed:\n%s", f)
	}

	z := filepath.Join(t.TempDir(), "b.zip")
	doppel(t, "logs", "-bundle", z, "-store", st)
	r, err := zip.OpenReader(z)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.File) != 2 || r.File[0].Name != "about.txt" {
		t.Errorf("bundle holds %d files", len(r.File))
	}
}

// If logs can't be kept, that must not stop the work.
func TestLogFolderNotWritable(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a-file")
	os.WriteFile(file, nil, 0o644)
	t.Setenv(runlog.EnvDir, filepath.Join(file, "logs"))
	doppel(t, "ingest", "-store", filepath.Join(t.TempDir(), "st"), "-log-level", "error", makeTree(t))
}
