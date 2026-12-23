package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fake is a Runner whose jobs report that they started and then wait to be
// told how to end.
type fake struct {
	started chan string // store of each job as it starts
	end     chan int    // exit code for the next job to finish
}

func newFake() *fake { return &fake{make(chan string, 20), make(chan int)} }

func (f *fake) run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	for i, a := range args {
		if a == "-store" {
			f.started <- args[i+1]
		}
	}
	select {
	case code := <-f.end:
		if code != 0 {
			fmt.Fprintln(stderr, "doppel: it broke")
		}
		return code
	case <-ctx.Done():
		return 130
	}
}

func newManager(t *testing.T, dir string, r Runner) *Manager {
	t.Helper()
	m, err := New(dir, r)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func submit(t *testing.T, m *Manager, s Spec) string {
	t.Helper()
	r, err := m.Submit(s)
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func waitStatus(t *testing.T, m *Manager, id, want string) Run {
	t.Helper()
	var r Run
	for i := 0; i < 500; i++ {
		if r, _ = m.Get(id); r.Status == want {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job is %q (%s), want %q", r.Status, r.Error, want)
	return r
}

func TestOneJobPerStoreButStoresInParallel(t *testing.T) {
	f := newFake()
	m := newManager(t, t.TempDir(), f.run)
	defer m.Close()
	a1 := submit(t, m, Spec{Kind: Verify, Store: "/a"})
	a2 := submit(t, m, Spec{Kind: GC, Store: "/a"})
	b1 := submit(t, m, Spec{Kind: Verify, Store: "/b"})
	got := map[string]bool{<-f.started: true, <-f.started: true}
	if !got["/a"] || !got["/b"] {
		t.Fatalf("started %v, want one job on each store", got)
	}
	select {
	case s := <-f.started:
		t.Fatalf("a second job started on %s while the first was running", s)
	case <-time.After(50 * time.Millisecond):
	}
	waitStatus(t, m, a2, Queued)
	f.end <- 0
	f.end <- 0
	if s := <-f.started; s != "/a" {
		t.Fatalf("queued job started on %s", s)
	}
	f.end <- 0
	for _, id := range []string{a1, a2, b1} {
		waitStatus(t, m, id, Done)
	}
}

// A job that fails must say so. (It once showed as canceled.)
func TestFailureIsNotCancellation(t *testing.T) {
	f := newFake()
	m := newManager(t, t.TempDir(), f.run)
	defer m.Close()
	bad := submit(t, m, Spec{Kind: Verify, Store: "/a"})
	f.end <- 1
	if r := waitStatus(t, m, bad, Failed); r.Error != "it broke" {
		t.Fatalf("error %q", r.Error)
	}
	<-f.started
	stop := submit(t, m, Spec{Kind: Verify, Store: "/a"})
	<-f.started
	if err := m.Cancel(stop); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, stop, Canceled)
	if err := m.Cancel(stop); !errors.Is(err, ErrFinished) {
		t.Fatalf("Cancel of a finished job = %v", err)
	}
}

func TestCancelQueuedAndRefuseForget(t *testing.T) {
	f := newFake()
	m := newManager(t, t.TempDir(), f.run)
	defer m.Close()
	g := submit(t, m, Spec{Kind: Forget, Store: "/a"})
	<-f.started
	for i := 0; i < maxPerStore-1; i++ {
		submit(t, m, Spec{Kind: Forget, Store: "/a", Snapshot: fmt.Sprint(i)})
		<-f.started
	}
	q := submit(t, m, Spec{Kind: Ingest, Store: "/a", Source: "/x"})
	if err := m.Cancel(g); !errors.Is(err, ErrCantStop) {
		t.Fatalf("Cancel of a running forget = %v", err)
	}
	if err := m.Cancel(q); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxPerStore; i++ {
		f.end <- 0
	}
	waitStatus(t, m, g, Done)
	waitStatus(t, m, q, Canceled)
	if len(f.started) != 0 {
		t.Fatal("a canceled job ran")
	}
}

func TestDoubleSubmitRefused(t *testing.T) {
	f := newFake()
	m := newManager(t, t.TempDir(), f.run)
	defer m.Close()
	s := Spec{Kind: Ingest, Store: "/a", Source: "/src"}
	submit(t, m, s)
	if _, err := m.Submit(s); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("second Submit = %v", err)
	}
}

// Progress comes from the command's own JSON logs, and history survives a
// restart. A job cut off by a crash is marked, not left "running" forever.
func TestProgressHistoryAndRestart(t *testing.T) {
	dir := t.TempDir()
	m := newManager(t, dir, func(_ context.Context, args []string, stdout, stderr io.Writer) int {
		if !strings.Contains(strings.Join(args, " "), "-- /src") {
			t.Errorf("source not protected by --: %v", args)
		}
		fmt.Fprint(stderr, `{"msg":"walk done"}`+"\n"+`{"msg":"progress","raw":{"files_done":1,"files_total":2,"bytes_done":10,"bytes_total":20,"bytes_new":5}}`+"\n")
		fmt.Fprint(stdout, "two\nlines") // no final newline
		fmt.Fprint(stderr, `{"msg":"ingest finished","run_id":"x","new_bytes":5}`+"\n")
		return 0
	})
	id := submit(t, m, Spec{Kind: Ingest, Store: "/a", Source: "/src"})
	waitStatus(t, m, id, Done)
	m.Close()

	crashed := filepath.Join(dir, "runs", "crashed.json")
	os.WriteFile(crashed, []byte(`{"id":"crashed","status":"running","spec":{"kind":"gc","store":"/a"}}`), 0o600)
	os.WriteFile(filepath.Join(dir, "runs", "junk.json"), []byte("{"), 0o600)

	m = newManager(t, dir, newFake().run)
	defer m.Close()
	r, err := m.Get(id)
	if err != nil || r.Progress == nil || r.Progress.BytesNew != 5 || r.Phase != "walk done" ||
		string(r.Result["new_bytes"]) != "5" || len(r.Samples) != 1 || len(r.Lines) != 4 || r.Lines[3].Text != "lines" {
		t.Fatalf("after restart: %+v, %v", r, err)
	}
	if r, _ := m.Get("crashed"); r.Status != Interrupted {
		t.Fatalf("crashed job is %q", r.Status)
	}
	if stores, plans := m.Config(); len(stores) != 1 || len(plans) != 1 || plans[0].Source != "/src" {
		t.Fatalf("config lost: %v %v", stores, plans)
	}
}

func TestCloseInterruptsAndPanicIsContained(t *testing.T) {
	f := newFake()
	m := newManager(t, t.TempDir(), func(ctx context.Context, a []string, o, e io.Writer) int {
		if a[0] == GC {
			panic("boom")
		}
		return f.run(ctx, a, o, e)
	})
	p := submit(t, m, Spec{Kind: GC, Store: "/p"})
	if r := waitStatus(t, m, p, Failed); !strings.Contains(r.Error, "boom") {
		t.Fatalf("error %q", r.Error)
	}
	id := submit(t, m, Spec{Kind: Verify, Store: "/a"})
	<-f.started
	m.Close()
	waitStatus(t, m, id, Interrupted)
	if _, err := m.Submit(Spec{Kind: Verify, Store: "/b"}); !errors.Is(err, ErrClosing) {
		t.Fatalf("Submit after Close = %v", err)
	}
}

// A browser tab that stops reading must not block jobs.
func TestSlowSubscriberIsDropped(t *testing.T) {
	m := newManager(t, t.TempDir(), func(_ context.Context, _ []string, o, _ io.Writer) int {
		for i := 0; i < 1000; i++ {
			fmt.Fprintln(o, i)
		}
		return 0
	})
	defer m.Close()
	ch, stop := m.Subscribe()
	defer stop()
	waitStatus(t, m, submit(t, m, Spec{Kind: Verify, Store: "/a"}), Done)
	n := 0
	for range ch { // ends only if the channel was closed
		n++
	}
	if n == 0 || n > 256 {
		t.Fatalf("received %d events", n)
	}
}

func TestWhichJobsRunTogether(t *testing.T) {
	in := func(src string) Spec { return Spec{Kind: Ingest, Store: "/s", Source: src} }
	to := func(dst string) Spec { return Spec{Kind: Restore, Store: "/s", To: dst} }
	gc, verify := Spec{Kind: GC, Store: "/s"}, Spec{Kind: Verify, Store: "/s"}
	for _, c := range []struct {
		name string
		a, b Spec
		want bool // must not overlap
	}{
		{"two backups", in("/docs"), in("/photos"), false},
		{"backup and restore elsewhere", in("/docs"), to("/tmp/out"), false},
		{"backup of a folder being restored", in("/docs"), to("/docs"), true},
		{"backup of a parent of it", in("/home"), to("/home/docs"), true},
		{"similar name is not a parent", in("/home/doc"), to("/home/docs"), false},
		{"two restores to one place", to("/out"), to("/out"), true},
		{"gc and backup", gc, in("/docs"), false},
		{"gc and restore", gc, to("/out"), false},
		{"two gcs", gc, gc, true},
		{"gc and verify", gc, verify, true},
		{"verify and backup", verify, in("/docs"), true},
		{"gc on another store", Spec{Kind: GC, Store: "/other"}, in("/docs"), false},
	} {
		if conflict(c.a, c.b) != c.want || conflict(c.b, c.a) != c.want {
			t.Errorf("%s: want conflict=%v both ways", c.name, c.want)
		}
	}
}

// Backups run side by side, but one that arrives after a waiting verify must
// queue behind it: otherwise a steady stream of backups would keep it out
// forever.
func TestBackupsInParallelButNotPastAWaitingVerify(t *testing.T) {
	f := newFake()
	m := newManager(t, t.TempDir(), f.run)
	defer m.Close()
	in := func(src string) Spec { return Spec{Kind: Ingest, Store: "/s", Source: src} }
	a, b := submit(t, m, in("/a")), submit(t, m, in("/b"))
	<-f.started
	<-f.started // both running at once
	check := submit(t, m, Spec{Kind: Verify, Store: "/s"})
	late := submit(t, m, in("/late"))
	waitStatus(t, m, late, Queued)
	f.end <- 0
	time.Sleep(20 * time.Millisecond)
	waitStatus(t, m, check, Queued) // one backup is still running
	f.end <- 0
	<-f.started
	waitStatus(t, m, check, Running)
	waitStatus(t, m, late, Queued)
	f.end <- 0
	<-f.started
	f.end <- 0
	for _, id := range []string{a, b, check, late} {
		waitStatus(t, m, id, Done)
	}
}

func TestAtMostFourPerStore(t *testing.T) {
	f := newFake()
	m := newManager(t, t.TempDir(), f.run)
	defer m.Close()
	for i := 0; i < maxPerStore+2; i++ {
		submit(t, m, Spec{Kind: Ingest, Store: "/s", Source: fmt.Sprintf("/%d", i)})
	}
	for i := 0; i < maxPerStore; i++ {
		<-f.started
	}
	select {
	case <-f.started:
		t.Fatal("too many jobs at once")
	case <-time.After(50 * time.Millisecond):
	}
	f.end <- 0
	<-f.started
}
