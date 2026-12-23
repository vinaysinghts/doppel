package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogsSearchesForTheLastFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOPPEL_LOG_DIR", dir)
	var out, errs bytes.Buffer
	args := []string{"logs", "-corpus", "../../testdata/triage/incidents", "-k", "1"}
	if code := run(args, &out, &errs); code != 0 || !strings.Contains(out.String(), "no failed run") {
		t.Fatalf("empty log: exit %d, %q %q", code, out.String(), errs.String())
	}
	now := time.Now()
	lines := ""
	for _, l := range [][3]string{
		{"aaaa1111", "command failed", "something old"},
		{"bbbb2222", "command failed", "restore: checksum mismatch after power loss"},
		{"cccc3333", "command finished", ""},
	} {
		lines += fmt.Sprintf(`{"time":%q,"level":"ERROR","msg":%q,"run_id":%q,"cmd":"restore","error":%q}`+"\n", now.Format(time.RFC3339Nano), l[1], l[0], l[2])
	}
	if err := os.WriteFile(filepath.Join(dir, "doppel-"+now.Format("2006-01-02")+".jsonl"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run(args, &out, &errs); code != 0 || !strings.Contains(out.String(), "run bbbb2222") || !strings.Contains(out.String(), "inc-002") {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errs.String())
	}
}
