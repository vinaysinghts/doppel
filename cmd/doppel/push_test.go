package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func pushTo(t *testing.T, url, st, src string, flags ...string) (string, int) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(context.Background(), append(append([]string{"push", "-server", url, "-store", st}, flags...), src), &out, &errOut)
	return out.String() + errOut.String(), code
}

// A folder pushed through the API must restore exactly, share chunks with a
// local backup of the same folder, and send nothing the second time.
func TestPushAndRestore(t *testing.T) {
	srv, m := startUI(t)
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "st")
	doppel(t, "ingest", "-store", st, "-log-level", "error", makeTree(t)) // creates the store
	m.AddStore(st)

	// A server that is busy now and then must not matter.
	var n atomic.Int64
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1)%5 == 3 {
			http.Error(w, "try later", http.StatusServiceUnavailable)
			return
		}
		r.URL.Host, r.URL.Scheme, r.RequestURI = strings.TrimPrefix(srv.URL, "http://"), "http", ""
		r.Host = r.URL.Host
		res, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer res.Body.Close()
		w.WriteHeader(res.StatusCode)
		b := new(bytes.Buffer)
		b.ReadFrom(res.Body)
		w.Write(b.Bytes())
	}))
	defer flaky.Close()

	extra := bytes.Repeat([]byte("only in this copy, "), 9000)
	os.WriteFile(filepath.Join(tree, "extra"), extra, 0o600)
	out, code := pushTo(t, flaky.URL, st, tree)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	out, code = pushTo(t, srv.URL, st, tree)
	if code != 0 || !strings.Contains(out, "sent 0 B") || !strings.Contains(out, "read: 0 files") {
		t.Fatalf("second push, exit %d\n%s", code, out)
	}
	// One changed file: only that one is read. All of them with -full.
	os.WriteFile(filepath.Join(tree, "extra"), append(extra, "more"...), 0o600)
	if out, code = pushTo(t, srv.URL, st, tree); code != 0 || !strings.Contains(out, "read: 1 files") {
		t.Fatalf("push after one change, exit %d\n%s", code, out)
	}
	if out, code = pushTo(t, srv.URL, st, tree, "-full"); code != 0 || !strings.Contains(out, "not opened: 0 files") || !strings.Contains(out, "100.0% of what was read didn't have to travel") {
		t.Fatalf("full push, exit %d\n%s", code, out)
	}

	to := filepath.Join(t.TempDir(), "out")
	r := runJob(t, srv, m, map[string]any{"kind": "restore", "store": st, "snapshot": latest(t, st, tree), "to": to})
	if r.Status != "done" {
		t.Fatal(r.Error)
	}
	files := 0
	filepath.Walk(tree, func(p string, info os.FileInfo, err error) error {
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(tree, p)
		a, _ := os.ReadFile(p)
		b, err := os.ReadFile(filepath.Join(to, rel))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs after push and restore (%v)", rel, err)
		}
		files++
		return nil
	})
	if files < 3 {
		t.Fatalf("compared only %d files", files)
	}
	// Both ways of backing up must describe a file alike: a local backup now
	// finds every pushed file unchanged and opens none.
	r = runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st})
	if r.Status != "done" || result(r, "read") != 0 {
		t.Errorf("local backup after a push read %d files", result(r, "read"))
	}
	if r = runJob(t, srv, m, map[string]any{"kind": "verify", "store": st}); r.Status != "done" {
		t.Errorf("verify: %s", r.Error)
	}
}

func latest(t *testing.T, st, root string) string {
	t.Helper()
	s, err := pickSnapshot(st, "latest", root)
	if err != nil {
		t.Fatal(err)
	}
	return s.ID
}

func TestPushExplainsWhatIsWrong(t *testing.T) {
	srv, _ := startUI(t)
	if out, code := pushTo(t, srv.URL, "nope", t.TempDir()); code != 1 || !strings.Contains(out, "no store") {
		t.Errorf("exit %d: %s", code, out)
	}
	if out, code := pushTo(t, "127.0.0.1:1", "x", t.TempDir()); code != 1 || !strings.Contains(out, "http://") {
		t.Errorf("exit %d: %s", code, out)
	}
}

// The API is behind the same guard as the UI.
func TestAPIIsGuarded(t *testing.T) {
	srv, _ := startUI(t)
	res, err := http.Post(srv.URL+"/v1/stores/x/snapshots", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("a request another web page could send got %d", res.StatusCode)
	}
}

// A damaged chunk of an unchanged file must make push read that file again.
func TestPushRepairsDamage(t *testing.T) {
	srv, do, _, root, st := practiceUI(t)
	if out, code := pushTo(t, srv.URL, st, root); code != 0 || !strings.Contains(out, "read: 0 files") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	do("damage")
	if r := do("verify"); result(r, "missing") != 1 {
		t.Fatalf("verify: %v", r.Result)
	}
	out, code := pushTo(t, srv.URL, st, root)
	if code != 0 || strings.Contains(out, "read: 0 files") || strings.Contains(out, "sent 0 B") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if r := do("verify"); result(r, "missing") != 0 {
		t.Fatalf("after the push: %v", r.Result)
	}
}
