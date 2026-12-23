package runlog

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestDaysAndCleanup(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "doppel-"+time.Now().Add(-40*24*time.Hour).Format(day)+".jsonl")
	other := filepath.Join(dir, "doppel-notes.jsonl") // not ours to delete
	os.WriteFile(old, []byte("{}\n"), 0o600)
	os.WriteFile(other, []byte("{}\n"), 0o600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("an old file was kept")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("a file without a date was deleted")
	}
	now := time.Now()
	s.now = func() time.Time { return now }
	log := slog.New(slog.NewJSONHandler(s, nil))
	log.Info("today")
	now = now.Add(24 * time.Hour)
	log.Info("tomorrow")
	if files, _ := Files(dir); len(files) != 3 {
		t.Fatalf("%v", files)
	}
}

func TestReadSkipsBrokenLinesAndConcurrentWritersDontMix(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ { // each with its own Sink, like separate processes
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(dir)
			if err != nil {
				t.Error(err)
				return
			}
			defer s.Close()
			log := slog.New(slog.NewJSONHandler(s, nil)).With("run_id", fmt.Sprint(w))
			for i := 0; i < 200; i++ {
				log.Info("line", "i", i, "pad", string(make([]byte, 300)))
			}
		}()
	}
	wg.Wait()
	files, _ := Files(dir)
	f, _ := os.OpenFile(files[0], os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"time":"2026-01-0`) // a crash in the middle of a line
	f.Close()
	n := map[string]int{}
	if err := Read(dir, time.Now().Add(-time.Hour), func(l Line) { n[l.Run]++ }); err != nil {
		t.Fatal(err)
	}
	for w := 0; w < 4; w++ {
		if n[fmt.Sprint(w)] != 200 {
			t.Fatalf("lines per writer: %v", n)
		}
	}
}
