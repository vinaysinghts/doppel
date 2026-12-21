package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	body := bytes.Repeat([]byte("doppel test data "), 4000) // ~68 KiB: several chunks
	for i, name := range []string{"a.txt", "b.txt", "sub/c.txt"} {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		data := body
		if i == 2 {
			data = append([]byte("different start "), body...)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Every log line must be valid JSON carrying the same run_id, and the run
// must be traceable from start to finish.
func TestIngestJSONLogsTraceTheRun(t *testing.T) {
	tree, store := writeTree(t), filepath.Join(t.TempDir(), "store")
	var out, logs bytes.Buffer
	code := run(context.Background(), []string{"ingest", "-store", store, "-log-level", "debug",
		"-log-format", "json", "-progress", "0", tree}, &out, &logs)
	if code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nlogs:\n%s", code, out.String(), logs.String())
	}
	runID := ""
	seen := map[string]int{}
	sc := bufio.NewScanner(&logs)
	for sc.Scan() {
		var rec map[string]any
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", sc.Text())
		}
		id, _ := rec["run_id"].(string)
		if runID == "" {
			runID = id
		}
		if id == "" || id != runID {
			t.Fatalf("run_id missing or changed: %q", sc.Text())
		}
		seen[rec["msg"].(string)]++
	}
	for _, msg := range []string{"ingest started", "index ready", "walk done", "file", "batch committed",
		"checkpoint written", "ingest finished"} {
		if seen[msg] == 0 {
			t.Errorf("no %q event in the logs; saw %v", msg, seen)
		}
	}
	if seen["file"] != 3 || seen["checkpoint written"] != 1 {
		t.Errorf("want 3 file events and 1 checkpoint, saw %v", seen)
	}
	for _, want := range []string{"ingested 3 files", "where the time went", "fsync wait", "read + chunk"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestIngestRejectsBadLogFlags(t *testing.T) {
	for _, args := range [][]string{{"-log-level", "loud"}, {"-log-format", "xml"}} {
		var out, errOut bytes.Buffer
		full := append([]string{"ingest", "-store", t.TempDir()}, append(args, t.TempDir())...)
		if code := run(context.Background(), full, &out, &errOut); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

// The second run over the same tree writes nothing and needs no fsync, and
// verify agrees with the store.
func TestReingestAndVerify(t *testing.T) {
	tree, store := writeTree(t), filepath.Join(t.TempDir(), "store")
	quiet := []string{"-log-level", "error", "-progress", "0"}
	for i := 0; i < 2; i++ {
		var out, logs bytes.Buffer
		if code := run(context.Background(), append(append([]string{"ingest", "-store", store}, quiet...), tree), &out, &logs); code != 0 {
			t.Fatalf("run %d: exit %d: %s", i, code, logs.String())
		}
		if i == 1 && !strings.Contains(out.String(), "0 new") {
			t.Fatalf("second ingest wrote data:\n%s", out.String())
		}
	}
	var out, logs bytes.Buffer
	if code := run(context.Background(), []string{"verify", "-store", store, "-log-level", "error"}, &out, &logs); code != 0 {
		t.Fatalf("verify exit %d:\n%s%s", code, out.String(), logs.String())
	}
}
