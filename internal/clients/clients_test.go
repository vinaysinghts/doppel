package clients

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var bg = context.Background()

func open(t *testing.T, path string) *Hub {
	t.Helper()
	h, err := Open(path, quick, func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h
}

var quick = Timing{Hold: 50 * time.Millisecond, Offline: 2 * time.Second, Silence: 300 * time.Millisecond, Stop: 300 * time.Millisecond}

func TestTokensAndNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	h := open(t, path)
	for _, bad := range []string{"", "Big", "a b", "-x", "x-", strings.Repeat("a", 41), "../x"} {
		if _, err := h.Add(bad); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	a, err := h.Add("a")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := h.Add("b")
	if _, err := h.Add("a"); err == nil {
		t.Error("the same name twice")
	}
	h = open(t, path) // after a restart
	if n, ok := h.ByToken(a); n != "a" || !ok {
		t.Error("token of a")
	}
	if n, ok := h.ByToken(b + "x"); ok {
		t.Error("wrong token is", n)
	}
	h.Remove("a")
	if _, ok := open(t, path).ByToken(a); ok {
		t.Error("the token of a removed client works")
	}
}

func TestTaskGoesToItsClientOnly(t *testing.T) {
	h := open(t, filepath.Join(t.TempDir(), "c.json"))
	h.Add("a")
	h.Add("b")
	if err := h.Do(bg, "a", Task{Kind: Browse}, nil); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("task for a client that never came: %v", err)
	}
	h.Poll(bg, "a", Question{})
	h.Poll(bg, "b", Question{})
	got := make(chan error, 1)
	var lines []string
	go func() {
		got <- h.Do(bg, "a", Task{Kind: Backup, Path: "/x"}, func(r Report) { lines = append(lines, r.Stdout...) })
	}()
	var task Task
	for ok := false; !ok; {
		if _, wrong, _ := h.Poll(bg, "b", Question{}); wrong {
			t.Fatal("b got the task of a")
		}
		task, ok, _ = h.Poll(bg, "a", Question{})
	}
	if _, err := h.Report(bg, "b", task.ID, Report{Seq: 1, Done: true}); !errors.Is(err, ErrNoTask) {
		t.Fatal("b reported on the task of a")
	}
	h.Report(bg, "a", task.ID, Report{Seq: 1, Stdout: []string{"one"}})
	h.Report(bg, "a", task.ID, Report{Seq: 1, Stdout: []string{"one"}}) // sent again
	h.Report(bg, "a", task.ID, Report{Seq: 2, Stdout: []string{"two"}, Done: true})
	if err := <-got; err != nil || strings.Join(lines, " ") != "one two" {
		t.Fatalf("%v %v", err, lines)
	}
}

func TestSilenceAndCancel(t *testing.T) {
	h := open(t, filepath.Join(t.TempDir(), "c.json"))
	h.Add("a")
	h.Poll(bg, "a", Question{})
	if err := h.Do(bg, "a", Task{}, func(Report) {}); err == nil || !strings.Contains(err.Error(), "stopped answering") {
		t.Fatalf("silent agent: %v", err)
	}
	ctx, cancel := context.WithCancel(bg)
	got := make(chan error, 1)
	go func() { got <- h.Do(ctx, "a", Task{}, func(Report) {}) }()
	var task Task
	for ok := false; !ok; {
		task, ok, _ = h.Poll(bg, "a", Question{})
	}
	cancel()
	for seq := 1; ; seq++ {
		stop, err := h.Report(bg, "a", task.ID, Report{Seq: seq})
		if err != nil {
			t.Fatal(err)
		}
		if stop {
			h.Report(bg, "a", task.ID, Report{Seq: seq + 1, Done: true, Exit: 130})
			break
		}
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func TestComingAndGoingIsNoticed(t *testing.T) {
	var n atomic.Int64
	h, _ := Open(filepath.Join(t.TempDir(), "c.json"), Timing{Hold: 20 * time.Millisecond, Offline: 200 * time.Millisecond}, func() { n.Add(1) })
	defer h.Close()
	h.Add("a")
	h.Poll(bg, "a", Question{Hello: Hello{Home: "/h"}})
	if i, _ := h.Get("a"); !i.Online || i.Home != "/h" {
		t.Fatalf("%+v", i)
	}
	before := n.Load()
	for i := 0; n.Load() == before; i++ {
		if i > 300 {
			t.Fatal("nobody was told that it left")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if i, _ := h.Get("a"); i.Online {
		t.Error("still online")
	}
}

func TestHangingUpIsNoticedSoon(t *testing.T) {
	h := open(t, filepath.Join(t.TempDir(), "c.json")) // Offline is 2 s, Left is 0
	h.Add("a")
	ctx, cancel := context.WithTimeout(bg, 10*time.Millisecond)
	defer cancel()
	h.Poll(ctx, "a", Question{})
	time.Sleep(100 * time.Millisecond)
	if i, _ := h.Get("a"); i.Online {
		t.Error("the agent hung up, and is still online")
	}
	h.Poll(bg, "a", Question{})
	if i, _ := h.Get("a"); !i.Online {
		t.Error("it came back")
	}
}

func TestLostAnswersAndRestarts(t *testing.T) {
	h := open(t, filepath.Join(t.TempDir(), "c.json"))
	h.Add("a")
	h.Poll(bg, "a", Question{})
	got := make(chan error, 1)
	go func() { got <- h.Do(bg, "a", Task{Path: "/x"}, func(Report) {}) }()
	next := func(running ...string) (Task, bool) {
		task, ok, _ := h.Poll(bg, "a", Question{Running: running})
		return task, ok
	}
	first, ok := next()
	for !ok {
		first, ok = next()
	}
	if again, ok := next(); !ok || again.ID != first.ID {
		t.Fatal("the answer got lost, and the task with it")
	}
	if _, ok := next(first.ID); ok {
		t.Fatal("handed out a task that is running")
	}
	h.Report(bg, "a", first.ID, Report{Seq: 1})
	next() // it had begun, and now the agent knows nothing of it
	if err := <-got; err == nil || !strings.Contains(err.Error(), "restarted") {
		t.Fatal(err)
	}
}
